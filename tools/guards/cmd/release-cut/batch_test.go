package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	appDir  = "platform/app/chart"
	cutTime = "20261219T000000Z"
)

// fakeRegistry holds each version once, as an OCI registry with immutable tags does.
type fakeRegistry struct {
	versions  map[string][]published
	count     map[string]int
	order     []string                   // "<dir> <version>" of each publish, in the order they are made
	signed    map[string]int             // the versions signed again when used again
	checkErr  error                      // what the start check's write returns
	readOnly  bool                       // the token may read and not write: the start check's write fails
	probes    int                        // the start check's writes to the scratch repository
	onPublish func(worktree, dir string) // called before each publish
}

func (r *fakeRegistry) Check() (string, error) {
	if r.checkErr != nil {
		return "", r.checkErr
	}
	if r.readOnly {
		return "", errors.New("denied: permission_denied: The token provided does not match expected scopes (write:packages)")
	}
	r.probes++
	return "", nil
}

func newFakeRegistry(appSeed string) *fakeRegistry {
	return &fakeRegistry{
		versions: map[string][]published{appDir: {{appSeed, "seed"}}, umbrellaDir: {{"1.4.0", "seed"}}},
		count:    map[string]int{},
		signed:   map[string]int{},
	}
}

func (r *fakeRegistry) List(_, dir string) ([]published, error) {
	return append([]published(nil), r.versions[dir]...), nil
}

var fakeDirs = map[string]string{"bp-app": appDir, "bp-catalyst-platform": umbrellaDir}

func (r *fakeRegistry) Holds(name, version string) (held, error) {
	h := r.hash(fakeDirs[name], version)
	return held{there: h != "", hash: h}, nil
}

func (r *fakeRegistry) Sign(name, version string) error {
	dir := fakeDirs[name]
	if r.hash(dir, version) == "" {
		return fmt.Errorf("%s %s is not published", dir, version)
	}
	r.signed[dir]++
	return nil
}

func (r *fakeRegistry) Publish(worktree, dir, version, hash string) error {
	if r.onPublish != nil {
		r.onPublish(worktree, dir)
	}
	for _, p := range r.versions[dir] {
		if p.Version == version {
			return fmt.Errorf("%s %s is published already", dir, version)
		}
	}
	r.versions[dir] = append(r.versions[dir], published{version, hash})
	r.count[dir]++
	r.order = append(r.order, dir+" "+version)
	return nil
}

func (r *fakeRegistry) hash(dir, version string) string {
	for _, p := range r.versions[dir] {
		if p.Version == version {
			return p.Hash
		}
	}
	return ""
}

// fakeSites writes the one lockstep site of each chart: the app's version in the umbrella's
// values, the umbrella's version in the kit.
type fakeSites struct{}

func (fakeSites) Write(worktree, dir, version string) error {
	switch dir {
	case appDir:
		return os.WriteFile(filepath.Join(worktree, umbrellaDir, "values.yaml"), []byte("app: "+version+"\n"), 0o600)
	case umbrellaDir:
		return os.WriteFile(filepath.Join(worktree, "clusters", "kit.yaml"), []byte("umbrella: "+version+"\n"), 0o600)
	}
	return fmt.Errorf("no lockstep site for %s", dir)
}

type logWriter struct{ t *testing.T }

func (w logWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

type fixture struct {
	work      string
	c0, p, d1 string
	reg       *fakeRegistry
}

func appValues(tag, digest string) string {
	return "image:\n  tag: " + tag + " # the app's image\n  digest: sha256:" + strings.Repeat(digest, 64) + "\n"
}

// cutFixture is a remote with an app chart and the umbrella on main, an image-tag move of the
// app on release/pending, and a pull request merged on main after it (the files of pr).
func cutFixture(t *testing.T, pr map[string]string, appSeed string) *fixture {
	t.Helper()
	needTools(t, "python3")
	_, work := scratchRemote(t)
	for name, text := range map[string]string{
		appDir + "/Chart.yaml":                 "apiVersion: v2\nname: bp-app\nversion: 1.0.0\n",
		appDir + "/values.yaml":                appValues("1.2.3", "a"),
		appDir + "/templates/app.yaml":         "kind: ConfigMap\n",
		umbrellaDir + "/Chart.yaml":            "apiVersion: v2\nname: bp-catalyst-platform\nversion: 1.4.0\n",
		umbrellaDir + "/values.yaml":           "app: 1.0.0\n",
		umbrellaDir + "/templates/config.yaml": "kind: ConfigMap\n",
		"clusters/kit.yaml":                    "umbrella: 1.4.0\n",
	} {
		writeFile(t, work, name, text)
	}
	f := &fixture{work: work, reg: newFakeRegistry(appSeed)}
	f.c0 = commitAll(t, work, "charts")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	writeFile(t, work, appDir+"/values.yaml", appValues("1.2.4", "b"))
	f.d1 = holdPins(t, work, "2026-12-18T00:00:00Z", "deploy: app 1.2.4", appDir+"/values.yaml")
	for name, text := range pr {
		writeFile(t, work, name, text)
	}
	f.p = commitAll(t, work, "feat: a pull request")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	return f
}

var appPR = map[string]string{appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {}\n"}

func contentScript(t *testing.T) string {
	return filepath.Join(repoRoot(t), "scripts", "check-chart-content-after-version.py")
}

func (f *fixture) options(t *testing.T) cutOptions {
	return cutOptions{repo: f.work, remote: "origin", time: cutTime, attempts: 3,
		releaseSet: contentCheck(contentScript(t)), reg: f.reg, sites: fakeSites{}, stderr: logWriter{t}}
}

// writer gives the checkout the release writer's SSH key and puts its public half in the allowed
// signers of main, as one more commit on the pull request (f.p moves to it).
func (f *fixture) writer(t *testing.T) {
	t.Helper()
	writeFile(t, f.work, signersFile, signingKey(t, f.work)+"\n")
	f.p = commitAll(t, f.work, "chore: the release writer's key")
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
}

// signed are the options of a cut whose commit is signed, as a cut that is pushed makes it.
func (f *fixture) signed(t *testing.T) cutOptions {
	o := f.options(t)
	o.sign = true
	return o
}

func (f *fixture) ref(t *testing.T, name string) string {
	t.Helper()
	if fields := strings.Fields(mustGit(t, f.work, "ls-remote", "--refs", "origin", "refs/heads/"+name)); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// holdPins runs the image writer (release-cut hold) on the paths the checkout dir changed, held
// at the time at, and returns release/pending after it; the checkout is clean again after it.
func holdPins(t *testing.T, dir, at, message string, paths ...string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if got := run(append([]string{"hold", "-repo", dir, "-message", message, "-time", at, "--"}, paths...), &out, &errb); got != 0 {
		t.Fatalf("hold %v = %d\n%s", paths, got, errb.String())
	}
	mustGit(t, dir, "reset", "--hard", "--quiet")
	lines := strings.Fields(out.String())
	if len(lines) < 2 || lines[len(lines)-1] != pendingRef {
		t.Fatalf("hold printed %q, want <sha> %s", out.String(), pendingRef)
	}
	return lines[len(lines)-2]
}

// pushPending is a later image-tag move the release writer holds at the time at.
func (f *fixture) pushPending(t *testing.T, tag, at string) string {
	t.Helper()
	writeFile(t, f.work, appDir+"/values.yaml", appValues(tag, "b"))
	return holdPins(t, f.work, at, "deploy: app "+tag, appDir+"/values.yaml")
}

// pins is the list release/pending holds.
func (f *fixture) pins(t *testing.T) []pin {
	t.Helper()
	_, held, err := fetchPending(gitRepo{dir: f.work}, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if len(held.bad) > 0 {
		t.Fatalf("release/pending holds lines that do not read:\n%s", held.report())
	}
	return held.pins
}

// wantPins: release/pending holds exactly the entries held at the times of at.
func (f *fixture) wantPins(t *testing.T, n int, at string) {
	t.Helper()
	list := f.pins(t)
	if len(list) != n {
		t.Fatalf("release/pending holds %d entries, want %d: %+v", len(list), n, list)
	}
	for _, p := range list {
		if p.Time != at {
			t.Errorf("release/pending keeps %+v, want only the entries held at %s", p, at)
		}
	}
}

func (f *fixture) wantPublishedOnce(t *testing.T) {
	t.Helper()
	for _, dir := range []string{appDir, umbrellaDir} {
		if n := f.reg.count[dir]; n != 1 {
			t.Errorf("%s was published %d times, want once", dir, n)
		}
	}
}

// failAt fails the n-th time the cut reaches step.
func failAt(step string, n int) func(string) error {
	seen := 0
	return func(s string) error {
		if s != step {
			return nil
		}
		seen++
		if seen == n {
			return errors.New("injected")
		}
		return nil
	}
}

// cleanCut is the commit a cut without a failure writes; equal fixtures write equal commits.
func cleanCut(t *testing.T) string {
	t.Helper()
	f := cutFixture(t, appPR, "1.0.0")
	sha, err := cut(f.options(t))
	if err != nil {
		t.Fatalf("the clean cut: %v", err)
	}
	return sha
}

func TestCutCleanRunIsOneCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	sha, err := cut(f.options(t))
	if err != nil {
		t.Fatal(err)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Fatalf("main is %s, want the cut %s", main, sha)
	}
	if parent := mustGit(t, f.work, "rev-parse", sha+"^"); parent != f.p {
		t.Errorf("the cut's parent is %s, want the pull request %s: one commit on main", parent, f.p)
	}
	for file, want := range map[string]string{
		appDir + "/Chart.yaml":       "version: 1.0.1",
		appDir + "/values.yaml":      "tag: 1.2.4 # the app's image",
		umbrellaDir + "/Chart.yaml":  "version: 1.4.1",
		umbrellaDir + "/values.yaml": "app: 1.0.1",
		"clusters/kit.yaml":          "umbrella: 1.4.1",
	} {
		if got := mustGit(t, f.work, "show", sha+":"+file); !strings.Contains(got, want) {
			t.Errorf("%s at the cut is %q, want %q in it", file, got, want)
		}
	}
	msg := mustGit(t, f.work, "log", "-1", "--format=%B", sha)
	for _, want := range []string{"chore(release): cut " + cutTime + " [skip ci]\n", "\nCandidate-Cut: " + cutTime + "\n", "\nPending-Applied: " + f.d1} {
		if !strings.Contains(msg, want) {
			t.Errorf("the cut's message lacks %q:\n%s", want, msg)
		}
	}
	f.wantPins(t, 0, "")
	if tree := mustGit(t, f.work, "ls-tree", "--name-only", f.ref(t, "release/pending")); tree != pinsFile {
		t.Errorf("release/pending holds %q, want only %s", tree, pinsFile)
	}
	f.wantPublishedOnce(t)
	// The one commit satisfies the release-set check that the cut's checks run again.
	if set, err := contentCheck(contentScript(t))(f.work, sha); err != nil || len(set) != 0 {
		t.Errorf("check-chart-content-after-version on the cut: %v %v", set, err)
	}
}

// C3: a failure at each step, then a run without it, ends in the same one commit, and nothing
// is published twice.
func TestCutRerunAfterFailureAtEachStep(t *testing.T) {
	t.Parallel()
	clean := cleanCut(t)
	for _, c := range []struct {
		step string
		n    int
	}{{"apply", 1}, {"publish", 1}, {"publish", 2}, {"sites", 1}, {"sites", 2}, {"commit", 1}, {"guards", 1}, {"push", 1}, {"reset", 1}} {
		t.Run(fmt.Sprintf("%s-%d", c.step, c.n), func(t *testing.T) {
			t.Parallel()
			f := cutFixture(t, appPR, "1.0.0")
			o := f.options(t)
			o.fail = failAt(c.step, c.n)
			_, err := cut(o)
			if c.step == "reset" {
				if err != nil {
					t.Fatalf("a failed reset of release/pending is a note, not an error: %v", err)
				}
				if pending := f.ref(t, "release/pending"); pending != f.d1 {
					t.Fatalf("release/pending is %s, want it untouched at %s", pending, f.d1)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "step "+c.step) {
					t.Fatalf("the first run returned %v, want the failure at %s", err, c.step)
				}
				if main := f.ref(t, "main"); main != f.p {
					t.Fatalf("main moved to %s after a failure at %s", main, c.step)
				}
			}
			o.fail = nil
			sha, err := cut(o)
			if err != nil {
				t.Fatalf("the second run: %v", err)
			}
			if sha != clean || f.ref(t, "main") != clean {
				t.Errorf("the second run ends at %s (main %s), want the clean cut %s", sha, f.ref(t, "main"), clean)
			}
			f.wantPins(t, 0, "")
			f.wantPublishedOnce(t)
		})
	}
}

// C3: the hash a version is published with is of the content packaged, the lockstep sites of
// the charts released before it included; a hash of the commit before them would reuse a
// version whose content differs.
func TestCutHashIsOfTheContentPackaged(t *testing.T) {
	t.Parallel()
	pr := map[string]string{
		appDir + "/templates/app.yaml":         "kind: ConfigMap\nmetadata: {}\n",
		umbrellaDir + "/templates/config.yaml": "kind: ConfigMap\nmetadata: {}\n",
	}
	var hashes []string
	for _, seed := range []string{"1.0.0", "1.0.5"} {
		f := cutFixture(t, pr, seed)
		sha, err := cut(f.options(t))
		if err != nil {
			t.Fatal(err)
		}
		values := mustGit(t, f.work, "show", sha+":"+umbrellaDir+"/values.yaml")
		hashes = append(hashes, f.reg.hash(umbrellaDir, "1.4.1"))
		t.Logf("app seed %s: umbrella values %q, umbrella hash %s", seed, values, hashes[len(hashes)-1])
	}
	if hashes[0] == "" || hashes[0] == hashes[1] {
		t.Errorf("the umbrella 1.4.1 has the hashes %q for different app versions in its values", hashes)
	}
}

// C3: main moved during the cut: the push is not forced; the cut starts again on the new head.
func TestCutRestartsWhenMainMoved(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	var q string
	o.fail = func(step string) error {
		if step == "push" && q == "" {
			writeFile(t, f.work, "docs/note.md", "merged while the cut ran\n")
			q = commitAll(t, f.work, "docs: a note")
			mustGit(t, f.work, "push", "--quiet", "origin", "main")
		}
		return nil
	}
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	if parent := mustGit(t, f.work, "rev-parse", sha+"^"); parent != q {
		t.Errorf("the cut's parent is %s, want the commit %s merged during the cut", parent, q)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Errorf("main is %s, want the cut %s", main, sha)
	}
	f.wantPublishedOnce(t)
}

// C3: a cut that stopped after its push is found by its trailer: a second run keeps the one
// commit and applies no later move of release/pending.
func TestCutRerunAfterPushKeepsOneCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.fail = failAt("reset", 1)
	b, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	f.pushPending(t, "1.2.5", "2026-12-19T01:00:00Z")
	o.fail = nil
	again, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	if again != b || f.ref(t, "main") != b {
		t.Errorf("the second run ends at %s (main %s), want the pushed cut %s", again, f.ref(t, "main"), b)
	}
	f.wantPins(t, 2, "2026-12-19T01:00:00Z") // held after the cut's time: kept for the next cut
	f.wantPublishedOnce(t)
}

// A cut a candidate names is done: the next cut writes its own commit on top of it and applies
// the moves pushed since.
func TestCutAfterACandidateWritesANewCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.fail = failAt("reset", 1)
	b, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.work, "push", "--quiet", "origin", b+":refs/heads/rc/"+cutTime+"-"+b[:7])
	f.pushPending(t, "1.2.5", "2026-12-19T12:00:00Z")
	o.fail = nil
	o.time = "20261220T000000Z"
	next, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	if next == b {
		t.Fatalf("the cut after the candidate %s reuses it", b)
	}
	if parent := mustGit(t, f.work, "rev-parse", next+"^"); parent != b {
		t.Errorf("the next cut's parent is %s, want the candidate's cut %s", parent, b)
	}
	if got := mustGit(t, f.work, "show", next+":"+appDir+"/values.yaml"); !strings.Contains(got, "tag: 1.2.5 ") {
		t.Errorf("the next cut does not apply the later move:\n%s", got)
	}
}

// C3: the cut drops from release/pending only the entries it read; a move held during the cut
// is kept.
func TestCutLostLeaseKeepsNewBump(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	var d2 string
	o.fail = func(step string) error {
		if step == "reset" && d2 == "" {
			d2 = f.pushPending(t, "1.2.5", "2026-12-18T12:00:00Z")
		}
		return nil
	}
	sha, err := cut(o)
	if err != nil {
		t.Fatalf("a move held during the cut is not an error: %v", err)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Errorf("main is %s, want the cut %s", main, sha)
	}
	f.wantPins(t, 2, "2026-12-18T12:00:00Z")
}

// C2: a failing guard stops the cut before its push.
func TestCutGuardFailureStopsBeforePush(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.guards = []string{"true", "exit 3"}
	_, err := cut(o)
	var r refusal
	if !errors.As(err, &r) || !strings.Contains(err.Error(), "nothing is pushed") {
		t.Fatalf("cut returned %v, want the refusal of the failing guard", err)
	}
	if main := f.ref(t, "main"); main != f.p {
		t.Errorf("main is %s after a failing guard, want it untouched at %s", main, f.p)
	}
	if pending := f.ref(t, "release/pending"); pending != f.d1 {
		t.Errorf("release/pending is %s after a failing guard, want it untouched at %s", pending, f.d1)
	}
	if len(f.reg.order) != 0 {
		t.Errorf("a refused cut published %v, want nothing", f.reg.order)
	}
}

// The charts are published after the guards from a clean checkout of the commit: what a guard
// leaves behind (built dependencies, a changed file) is in no package.
func TestCutPublishesACleanCheckoutAfterTheGuards(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.guards = []string{"mkdir -p " + appDir + "/charts && echo x > " + appDir + "/charts/left.tgz && echo x >> " + appDir + "/values.yaml"}
	seen := 0
	f.reg.onPublish = func(worktree, dir string) {
		seen++
		if left := mustGit(t, worktree, "status", "--porcelain", "--ignored"); left != "" {
			t.Errorf("%s is packaged from a checkout that is not the commit:\n%s", dir, left)
		}
	}
	if _, err := cut(o); err != nil {
		t.Fatal(err)
	}
	if seen != 2 {
		t.Errorf("%d charts published, want 2", seen)
	}
}

// A main that moved while the guards ran starts the cut again before anything is published: the
// first attempt's commit could not have landed.
func TestCutPublishesNothingForAMainThatMovedDuringTheGuards(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	moved := false
	o.fail = func(step string) error {
		if step == "guards" && !moved {
			moved = true
			f.onMain(t, "feat: merged during the guards", map[string]string{appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {name: two}\n"})
		}
		return nil
	}
	if _, err := cut(o); err != nil {
		t.Fatal(err)
	}
	if want := []string{appDir + " 1.0.1", umbrellaDir + " 1.4.1"}; strings.Join(f.reg.order, ", ") != strings.Join(want, ", ") {
		t.Errorf("published %q, want %q: nothing of the attempt that could not land", f.reg.order, want)
	}
}

// A dry run makes and judges the one commit, reads the registry, and changes no ref and no chart.
func TestCutDryRunPushesAndPublishesNothing(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.dry, o.reg = true, dryRegistry{registry: f.reg, w: logWriter{t}}
	o.guards = []string{`test "$CUT_COMMIT" = "$(git rev-parse HEAD)"`}
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	if sha == f.p || !strings.Contains(mustGit(t, f.work, "log", "-1", "--format=%B", sha), "Candidate-Cut: "+cutTime) {
		t.Fatalf("the dry run returned %s, want the would-be cut commit over %s", sha, f.p)
	}
	if strings.TrimSpace(mustGit(t, f.work, "rev-parse", sha+"^")) != f.p {
		t.Errorf("the dry run's commit %s is not a child of main %s", sha, f.p)
	}
	if main, pending := f.ref(t, "main"), f.ref(t, "release/pending"); main != f.p || pending != f.d1 {
		t.Errorf("after a dry run main is %s and release/pending %s, want them untouched at %s and %s", main, pending, f.p, f.d1)
	}
	for dir, n := range f.reg.count {
		if n != 0 {
			t.Errorf("the dry run published %s %d times", dir, n)
		}
	}
}

// noGitIdentity takes away every git identity the process could have, as on a runner whose
// checkout has no git identity configured: no author or committer variable, no EMAIL, no global
// or system config, and no address guessed from the host's names (user.useConfigOnly).
func noGitIdentity(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":  os.DevNull,
		"GIT_CONFIG_SYSTEM":  os.DevNull,
		"HOME":               t.TempDir(),
		"XDG_CONFIG_HOME":    t.TempDir(),
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "user.useConfigOnly",
		"GIT_CONFIG_VALUE_0": "true",
	} {
		t.Setenv(k, v)
	}
}

// wantReleaseWriter fails unless commit's author and committer are both releaseWriter.
func wantReleaseWriter(t *testing.T, dir, commit, what string) {
	t.Helper()
	want := releaseWriter.name + " <" + releaseWriter.email + ">"
	for _, format := range []string{"%an <%ae>", "%cn <%ce>"} {
		if got := mustGit(t, dir, "log", "-1", "--format="+format, commit); got != want {
			t.Errorf("%s %s: %s is %q, want %q", what, short(commit), format, got, want)
		}
	}
}

// The cut states the identity of its commits itself: with no git identity in the environment or
// the config, a dry run and a pushed, signed cut both make their commits (the rounds, the cut's,
// the drop of release/pending), and each carries releaseWriter as author and committer.
func TestCutCommitsAsTheReleaseWriterWithNoGitIdentity(t *testing.T) {
	t.Run("dry run", func(t *testing.T) {
		f := cutFixture(t, appPR, "1.0.0")
		o := f.options(t)
		o.dry, o.reg = true, dryRegistry{registry: f.reg, w: logWriter{t}}
		noGitIdentity(t)
		sha, err := cut(o)
		if err != nil {
			t.Fatal(err)
		}
		if sha == f.p {
			t.Fatalf("the dry run made no commit over %s", f.p)
		}
		wantReleaseWriter(t, f.work, sha, "the dry run's commit")
	})
	t.Run("pushed and signed", func(t *testing.T) {
		f := cutFixture(t, appPR, "1.0.0")
		f.writer(t)
		o := f.signed(t)
		noGitIdentity(t)
		sha, err := cut(o)
		if err != nil {
			t.Fatal(err)
		}
		if main := f.ref(t, "main"); main != sha {
			t.Fatalf("main is %s, want the cut %s", main, sha)
		}
		wantReleaseWriter(t, f.work, sha, "the cut on main")
		wantReleaseWriter(t, f.work, f.ref(t, "release/pending"), "the drop of release/pending")
	})
}

// An absent release/pending is not made by the cut; the first image move makes it.
func TestCutLeavesAnAbsentPendingAbsent(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	mustGit(t, f.work, "push", "--quiet", "origin", ":refs/heads/release/pending")
	sha, err := cut(f.options(t))
	if err != nil {
		t.Fatal(err)
	}
	if main := f.ref(t, "main"); main != sha || !strings.Contains(mustGit(t, f.work, "log", "-1", "--format=%B", sha), "Pending-Applied: none") {
		t.Errorf("main is %s, want the cut %s that applied nothing from release/pending", main, sha)
	}
	if pending := f.ref(t, "release/pending"); pending != "" {
		t.Errorf("release/pending is %s after a cut without it, want it absent", pending)
	}
}

// No git command of a hold or a cut leaves background maintenance behind: its worktree prune can
// delete the entry of the cut's work tree while git worktree add still makes it.
func TestCutStartsNoGitMaintenance(t *testing.T) {
	f := cutFixture(t, appPR, "1.0.0")
	// The remote is a local folder, so the git that receives a push is in the trace too; its
	// maintenance is the remote's and has no work tree of the cut.
	mustGit(t, mustGit(t, f.work, "remote", "get-url", "origin"), "config", "receive.autogc", "false")
	traces := t.TempDir()
	t.Setenv("GIT_TRACE", filepath.Join(traces, "git.log"))
	writeFile(t, f.work, appDir+"/values.yaml", appValues("1.2.5", "c"))
	holdPins(t, f.work, "2026-12-18T01:00:00Z", "deploy: app 1.2.5", appDir+"/values.yaml")
	if _, err := cut(f.options(t)); err != nil {
		t.Fatal(err)
	}
	trace, err := fs.ReadFile(os.DirFS(traces), "git.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"git fetch ", "git worktree add "} {
		if !strings.Contains(string(trace), want) {
			t.Fatalf("the trace holds no %q: it did not see the cut's git", want)
		}
	}
	for _, l := range strings.Split(string(trace), "\n") {
		if strings.Contains(l, "maintenance run") || strings.Contains(l, "gc --auto") {
			t.Errorf("a git command of the tool started maintenance: %s", l)
		}
	}
}

// C2: the guards judge the cut's own commit, checked out, with CUT_COMMIT and CUT_BASE.
func TestCutGuardJudgesTheCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.guards = []string{`test "$CUT_COMMIT" = "$(git rev-parse HEAD)" && test "$CUT_BASE" = ` + f.p +
		` && grep -q "tag: 1.2.4" ` + appDir + `/values.yaml && grep -q "umbrella: 1.4.1" clusters/kit.yaml`}
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Errorf("main is %s, want the cut %s", main, sha)
	}
}

func TestApplyLineKeepsTheWinningValue(t *testing.T) {
	d := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	for _, c := range []struct{ name, ours, base, theirs, want string }{
		{"only pending moved", "  tag: 1.2.3", "  tag: 1.2.3", "  tag: 1.2.4", "  tag: 1.2.4"},
		{"main holds the move already", "  tag: 1.2.4", "  tag: 1.2.3", "  tag: 1.2.4", "  tag: 1.2.4"},
		{"the higher version on main wins", "  tag: 1.2.6 # pin", "  tag: 1.2.3 # pin", "  tag: 1.2.4 # pin", "  tag: 1.2.6 # pin"},
		{"the higher version on pending wins", "  tag: 1.2.4", "  tag: 1.2.3", "  tag: 1.10.0", "  tag: 1.10.0"},
		{"a digest from pending wins", "  digest: " + d("a"), "  digest: " + d("b"), "  digest: " + d("c"), "  digest: " + d("c")},
		{"a commit id from pending wins", "  rev: abcdef1", "  rev: 1234567", "  rev: 7654321", "  rev: 7654321"},
		{"the later time wins", `  at: "2026-12-03T00:00:00Z"`, `  at: "2026-12-01T00:00:00Z"`, `  at: "2026-12-02T00:00:00Z"`, `  at: "2026-12-03T00:00:00Z"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := mergeLine(c.ours, c.base, c.theirs)
			if err != nil || got != c.want {
				t.Errorf("mergeLine(%q, %q, %q) = %q, %v; want %q", c.ours, c.base, c.theirs, got, err, c.want)
			}
		})
	}
}

func TestApplyLineRefusesMoreThanAVersion(t *testing.T) {
	for _, c := range []struct{ name, ours, base, theirs string }{
		{"main changed the key", "  tags: 1.2.6", "  tag: 1.2.3", "  tag: 1.2.4"},
		{"a version and a time do not compare", "  at: 1.2.6", "  at: 1.2.3", "  at: 2026-12-02T00:00:00Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var r refusal
			if _, err := mergeLine(c.ours, c.base, c.theirs); !errors.As(err, &r) {
				t.Errorf("mergeLine(%q, %q, %q) returned %v, want a refusal", c.ours, c.base, c.theirs, err)
			}
		})
	}
}

func TestChooseVersion(t *testing.T) {
	for _, c := range []struct {
		name, current, hash string
		list                []published
		want                string
		reused              bool
	}{
		{"first release", "1.0.0", "h", nil, "1.0.1", false},
		{"above the registry", "1.0.0", "h", []published{{"1.0.5", "x"}, {"1.0.3", "y"}}, "1.0.6", false},
		{"a version with this content is used again", "1.0.0", "h", []published{{"1.0.1", "h"}, {"1.0.2", "x"}}, "1.0.1", true},
		{"the current version is never used again", "1.0.1", "h", []published{{"1.0.1", "h"}}, "1.0.2", false},
		{"a prefix stays", "v2.3.9", "h", nil, "v2.3.10", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, reused := chooseVersion(c.list, c.current, c.hash)
			if got != c.want || reused != c.reused {
				t.Errorf("chooseVersion = %s, %v; want %s, %v", got, reused, c.want, c.reused)
			}
		})
	}
	for in, want := range map[string]string{"0": "1", "9": "10", "099": "100", "41": "42"} {
		if got := incrementDigits(in); got != want {
			t.Errorf("incrementDigits(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunBatchExitCodes(t *testing.T) {
	needTools(t, "bash")
	f := cutFixture(t, appPR, "1.0.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	base := []string{"batch", "-repo", f.work, "-time", cutTime, "-content-check", contentScript(t), "-dry-run"}
	for _, c := range []struct {
		name string
		args []string
		want int
	}{
		{"a bad time", []string{"batch", "-time", "19 December"}, 2},
		{"no attempt", []string{"batch", "-attempts", "0"}, 2},
		{"a registry that is not oci", append(append([]string(nil), base...), "-registry", "https://ghcr.io/openova-io"), 2},
		{"a registry and no way to sign", append(append([]string(nil), base...), "-registry", "oci://ghcr.io/openova-io"), 2},
		{"an argument after the flags", []string{"batch", "extra"}, 2},
		{"an unknown flag", []string{"batch", "-nope"}, 2},
		{"a remote that is not there", append(append([]string(nil), base...), "-remote", "nowhere"), 2},
		{"a failing guard", append(append([]string(nil), base...), "-guard", "false"), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(c.args, &stdout, &stderr); got != c.want || stdout.Len() != 0 {
				t.Errorf("run(%q) = %d, stdout %q; want %d\n%s", c.args, got, stdout.String(), c.want, stderr.String())
			}
		})
	}
	if main := f.ref(t, "main"); main != f.p {
		t.Fatalf("main moved to %s in the failing runs", main)
	}
	if pending := f.ref(t, "release/pending"); pending != f.d1 {
		t.Fatalf("release/pending moved to %s in the failing runs", pending)
	}
}

// Q2: a cut that is pushed refuses to start without everything a whole cut needs (the registry,
// a way to sign the charts, the guards, the release writer's signing key), before it writes
// anything.
func TestRunBatchRefusesWithoutWhatACutNeeds(t *testing.T) {
	needTools(t, "bash", "ssh-keygen")
	f := cutFixture(t, appPR, "1.0.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	full := map[string]string{"-registry": "oci://ghcr.io/openova-io", "-sign-key": "env://K", "-guard": "true"}
	args := func(drop string) []string {
		a := []string{"batch", "-repo", f.work, "-time", cutTime, "-content-check", contentScript(t)}
		for _, flag := range []string{"-registry", "-sign-key", "-guard"} {
			if flag != drop {
				a = append(a, flag, full[flag])
			}
		}
		return a
	}
	refused := func(name string, a []string, want string) {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := run(a, &stdout, &stderr); got != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), want) {
				t.Errorf("run(%q) = %d, stdout %q, stderr %q; want 1 naming %q", a, got, stdout.String(), stderr.String(), want)
			}
		})
	}
	refused("no signing key for the cut's commit", args(""), "SSH signing key")
	signingKey(t, f.work)
	for _, drop := range []string{"-registry", "-sign-key", "-guard"} {
		refused("no "+drop, args(drop), drop)
	}
	refused("no program the charts are signed with", append(args(""), "-syft", filepath.Join(t.TempDir(), "syft")), "the program")
	if main := f.ref(t, "main"); main != f.p {
		t.Errorf("main moved to %s in a refused cut", main)
	}
	if pending := f.ref(t, "release/pending"); pending != f.d1 {
		t.Errorf("release/pending moved to %s in a refused cut", pending)
	}
}

// Q2: a re-run that finds a cut's commit on main whose release is incomplete completes it: it
// publishes what is missing for that commit, and never takes the commit as done.
func TestCutRerunCompletesAnIncompleteRelease(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	sha, h := f.cutAndLose(t)
	again, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	if again != sha || f.ref(t, "main") != sha {
		t.Errorf("the re-run ends at %s (main %s), want the cut's commit %s completed, not a new one", again, f.ref(t, "main"), sha)
	}
	f.wantCompleted(t, h)
}

// cutAndLose makes a signed cut and then loses the publish of the app chart's 1.0.1 (a cut that
// stopped after its push): the cut's commit and the content hash the chart was published with.
func (f *fixture) cutAndLose(t *testing.T) (string, string) {
	t.Helper()
	sha, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	h := f.reg.hash(appDir, "1.0.1")
	if h == "" {
		t.Fatalf("the cut did not publish %s 1.0.1", appDir)
	}
	var kept []published
	for _, p := range f.reg.versions[appDir] {
		if p.Version != "1.0.1" {
			kept = append(kept, p)
		}
	}
	f.reg.versions[appDir] = kept
	return sha, h
}

func (f *fixture) wantCompleted(t *testing.T, h string) {
	t.Helper()
	if got := f.reg.hash(appDir, "1.0.1"); got != h {
		t.Errorf("%s 1.0.1 is published with %q after the re-run, want the cut's content %q", appDir, got, h)
	}
	if f.reg.count[appDir] != 2 || f.reg.count[umbrellaDir] != 1 {
		t.Errorf("publishes: %s %d, %s %d; want the missing chart published again and the rest once", appDir, f.reg.count[appDir], umbrellaDir, f.reg.count[umbrellaDir])
	}
}

// T4a: EVERY cut since the newest candidate whose release is incomplete is completed, oldest first,
// each from its own tree: the cut is found by its trailer and signature anywhere in main's history,
// below later commits and below a later cut. Two cuts each lost a publish (the older one the app's
// 1.0.1, the newer one the umbrella's 1.4.2) and ordinary commits landed after both: one run
// publishes both again with the content each cut published, the older cut's version first, and
// makes no new cut. A run that completed only the newest cut leaves the app's 1.0.1 missing and
// fails here; a run that completed the newest cut first fails on the order.
func TestCutCompletesEveryIncompleteCutBelowLaterCommits(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	first, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
	mustGit(t, f.work, "reset", "--hard", "--quiet", "origin/main")
	f.onMain(t, "feat: a second change of the app", map[string]string{appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {name: two}\n"})
	second, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	if second == first || f.reg.hash(appDir, "1.0.2") == "" || f.reg.hash(umbrellaDir, "1.4.2") == "" {
		t.Fatalf("the second cut %s (first %s) did not publish %s 1.0.2 and %s 1.4.2: %v", second, first, appDir, umbrellaDir, f.reg.versions)
	}
	hApp, hUmbrella := f.lose(t, appDir, "1.0.1"), f.lose(t, umbrellaDir, "1.4.2")
	mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
	mustGit(t, f.work, "reset", "--hard", "--quiet", "origin/main")
	f.onMain(t, "docs: a later change", map[string]string{"docs/later.md": "later\n"})
	head := f.ref(t, "main")
	before := len(f.reg.order)
	got, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	// The Completed lines are one per publish, in the order the publishes are made: the older
	// cut's version first. A run that completes the newest cut first publishes the umbrella's 1.4.2
	// before the app's 1.0.1 and fails here.
	if done, want := f.reg.order[before:], []string{appDir + " 1.0.1", umbrellaDir + " 1.4.2"}; strings.Join(done, ", ") != strings.Join(want, ", ") {
		t.Errorf("the run completed %q, want %q: the older cut first", done, want)
	}
	if got != head || f.ref(t, "main") != head {
		t.Errorf("the run ends at %s (main %s), want main %s unchanged: completing is no new cut", got, f.ref(t, "main"), head)
	}
	if a, u := f.reg.hash(appDir, "1.0.1"), f.reg.hash(umbrellaDir, "1.4.2"); a != hApp || u != hUmbrella {
		t.Errorf("after the run %s 1.0.1 is %q and %s 1.4.2 is %q; want each cut's own content %q and %q", appDir, a, umbrellaDir, u, hApp, hUmbrella)
	}
	if f.reg.count[appDir] != 3 || f.reg.count[umbrellaDir] != 3 {
		t.Errorf("publishes: %s %d, %s %d; want 3 and 3 (two cuts, then each lost version once)", appDir, f.reg.count[appDir], umbrellaDir, f.reg.count[umbrellaDir])
	}
}

// lose removes a published version from the registry (a cut that stopped after its push) and
// returns the content hash it was published with.
func (f *fixture) lose(t *testing.T, dir, version string) string {
	t.Helper()
	h := f.reg.hash(dir, version)
	if h == "" {
		t.Fatalf("%s %s was never published", dir, version)
	}
	var kept []published
	for _, p := range f.reg.versions[dir] {
		if p.Version != version {
			kept = append(kept, p)
		}
	}
	f.reg.versions[dir] = kept
	return h
}

// T4a: a commit that carries the trailer without the release writer's signature is no cut: its
// Released lines publish nothing; and a cut older than the newest candidate is not looked at.
func TestCutPassesOverAnUnsignedTrailerAndCutsBeforeTheCandidate(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	sha, _ := f.cutAndLose(t)
	mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
	mustGit(t, f.work, "reset", "--hard", "--quiet", "origin/main")
	f.onMain(t, "docs: after the candidate", map[string]string{"docs/later.md": "later\n"})
	later := f.ref(t, "main")
	mustGit(t, f.work, "push", "--quiet", "origin", later+":refs/heads/rc/20261218T000000Z-"+later[:7])
	f.onMain(t, "chore(release): forged\n\nReleased:\n  "+umbrellaDir+" 9.9.9\n\nCandidate-Cut: 2026-12-18T00:00:00Z\nPending-Applied: none", map[string]string{"docs/forged.md": "x\n"})
	head := f.ref(t, "main")
	got, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	if got != head {
		t.Errorf("the cut is at %s, want main %s unchanged (nothing to complete, apply or release)", got, head)
	}
	if f.reg.count[appDir] != 1 || f.reg.count[umbrellaDir] != 1 || f.reg.hash(umbrellaDir, "9.9.9") != "" {
		t.Errorf("publishes: %s %d, %s %d (9.9.9 %q); want the cut %s before the candidate and the unsigned trailer left alone", appDir, f.reg.count[appDir], umbrellaDir, f.reg.count[umbrellaDir], f.reg.hash(umbrellaDir, "9.9.9"), sha[:7])
	}
}

// T4b: a cut that is pushed proves before its first write that the checkout's key signs a commit
// main's allowed signers accept and that the registry takes a write (a token that may only read
// refuses).
func TestCutStartCheckRefusesBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, says string
		setup      func(f *fixture)
	}{
		{"a key that is not in the allowed signers", "is not good against", func(f *fixture) { signingKey(t, f.work) }},
		{"no allowed signers on main", "nothing is written", func(f *fixture) { f.signersGone(t) }},
		{"a key that cannot sign", "does not sign a commit", func(f *fixture) {
			mustGit(t, f.work, "config", "user.signingkey", filepath.Join(t.TempDir(), "no-such-key"))
		}},
		{"a registry that refuses the login", "refuses a write", func(f *fixture) { f.reg.checkErr = errors.New("HTTP 401") }},
		{"a read-only token", "refuses a write", func(f *fixture) { f.reg.readOnly = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			f.writer(t)
			c.setup(f)
			_, err := cut(f.signed(t))
			var r refusal
			if !errors.As(err, &r) || !strings.Contains(err.Error(), "nothing is written") || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("cut = %v, want a refusal before any write naming %q", err, c.says)
			}
			if main, pending := f.ref(t, "main"), f.ref(t, "release/pending"); main != f.p || pending != f.d1 {
				t.Errorf("main %s, release/pending %s after the refusal; want %s, %s", main, pending, f.p, f.d1)
			}
			if n := f.reg.count[appDir] + f.reg.count[umbrellaDir]; n != 0 {
				t.Errorf("%d chart(s) published by a refused cut", n)
			}
		})
	}
}

// signersGone removes the allowed signers from main (f.p moves).
func (f *fixture) signersGone(t *testing.T) {
	t.Helper()
	mustGit(t, f.work, "rm", "--quiet", signersFile)
	f.p = commitAll(t, f.work, "chore: no release writer")
	mustGit(t, f.work, "push", "--quiet", "origin", "main")
}
