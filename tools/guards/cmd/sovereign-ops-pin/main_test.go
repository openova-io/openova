package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The build workflow of a test tree: the push paths are the code but one excluded file, a module
// file, the folder that holds the catalogue a cut rewrites (a push path of the real workflow too),
// and the workflow itself; docs/ runs it on a pull request only, so a change there never ages the
// image.
const workflowFixture = `name: build-sovereign-ops
on:
  push:
    branches: [main]
    paths:
      - 'core/cmd/sovereign-ops/**'
      - '!core/cmd/sovereign-ops/README.md'
      # the module file of the code it builds
      - "core/go.mod"
      - products/catalyst/bootstrap/api/internal/**
      - .github/workflows/build-sovereign-ops.yaml
  pull_request:
    paths:
      - 'docs/**'
  workflow_dispatch:
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Push the pin
        id: deploy_commit
        uses: ./.github/actions/deploy-bump
        with:
          paths: kit/slot.yaml chart/values.yaml
`

const workflowPath = ".github/workflows/build-sovereign-ops.yaml"

func kit(tag string) string {
	return "images:\n  - name: ghcr.io/openova-io/openova/sovereign-ops\n    newTag: " + tag + "\n"
}

func values(tag string) string {
	return "image:\n  repository: ghcr.io/openova-io/openova/sovereign-ops\n  tag: \"" + tag + "\"  # sovereign-ops pin\n"
}

type tree struct {
	t   *testing.T
	dir string
}

func newTree(t *testing.T) *tree {
	t.Helper()
	r := &tree{t: t, dir: t.TempDir()}
	// A test judges HEAD unless it sets the base, also when it runs inside a cut.
	t.Setenv("CUT_BASE", "")
	r.git("init", "--quiet", "-b", "main")
	r.write(workflowPath, workflowFixture)
	r.write("docs/README.md", "docs\n")
	r.commit("the base")
	return r
}

func (r *tree) git(args ...string) string {
	r.t.Helper()
	out, err := git(r.dir, append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *tree) write(path, text string) {
	r.t.Helper()
	p := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// commit commits the whole tree and answers its hash.
func (r *tree) commit(msg string) string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "--quiet", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// code changes the image's code: a commit on a push path.
func (r *tree) code(msg string) string {
	r.write("core/cmd/sovereign-ops/main.go", "package main\n\n// "+msg+"\n")
	return r.commit(msg)
}

// pin pins the kit site and the chart site, as the build's pin step does.
func (r *tree) pin(kitTag, valuesTag string) string {
	r.write("kit/slot.yaml", kit(kitTag))
	r.write("chart/values.yaml", values(valuesTag))
	return r.commit("deploy: pin sovereign-ops")
}

func (r *tree) judge(args ...string) (int, string) {
	var out bytes.Buffer
	code := run(append([]string{"-repo", r.dir}, args...), &out)
	return code, out.String()
}

func short(h string) string { return h[:7] }

func wants(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("the report does not name %q:\n%s", p, out)
		}
	}
}

func TestACurrentPinPasses(t *testing.T) {
	r := newTree(t)
	c := r.code("the image's code")
	r.pin(short(c), short(c))
	r.write("docs/b.md", "a pull-request path only\n")
	r.commit("docs")
	code, out := r.judge()
	if code != 0 {
		t.Fatalf("a pin of the newest build commit: exit %d, want 0\n%s", code, out)
	}
	wants(t, out, "holds", c[:12])

	// A pin of a later commit that changed no push path holds the same code: it passes too.
	r.write("docs/c.md", "after the build\n")
	later := r.commit("a later commit on no push path")
	r.pin(short(later), short(later))
	if code, out := r.judge(); code != 0 {
		t.Fatalf("a pin of a commit after the newest build commit: exit %d, want 0\n%s", code, out)
	}
}

func TestAnOlderPinIsRefused(t *testing.T) {
	r := newTree(t)
	old := r.code("the first build")
	newer := r.code("the second build")
	r.pin(short(old), short(old))
	code, out := r.judge()
	if code != 1 {
		t.Fatalf("a pin older than the newest build commit: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "REFUSED", "older than the code", "kit/slot.yaml:3", "chart/values.yaml:3", old[:12], newer[:12], "1 commit(s)", workflowPath, "workflow_dispatch")
}

// catalogue is the file a cut regenerates with every chart it releases, on a push path.
const catalogue = "products/catalyst/bootstrap/api/internal/catalog/blueprints.json"

func TestTheCutIsJudgedFromItsBase(t *testing.T) {
	r := newTree(t)
	old := r.code("the build before")
	r.pin(short(old), short(old))
	c := r.code("the newest build")
	// On main the kit site is pinned at once; the chart site is held on release/pending.
	r.write("kit/slot.yaml", kit(short(c)))
	base := r.commit("deploy: pin sovereign-ops in the kit")
	// The cut's own commit: the held pin applied, a chart released, the catalogue regenerated,
	// and a file on a push path that is not the catalogue, which only the base can let pass.
	r.write("chart/values.yaml", values(short(c)))
	r.write("chart/Chart.yaml", "version: 1.0.1\n")
	r.write(catalogue, "{\"version\": \"1.0.1\"}\n")
	r.write("core/cmd/sovereign-ops/written-by-the-cut.txt", "1.0.1\n")
	cut := r.commit("chore(release): cut [skip ci]")

	t.Setenv("CUT_BASE", base)
	code, out := r.judge()
	if code != 0 {
		t.Fatalf("a cut whose own commit touches a push path, judged from its base: exit %d, want 0\n%s", code, out)
	}
	wants(t, out, "holds", c[:12], "history of "+base[:12])
	if code, out := r.judge("-base", base); code != 0 {
		t.Fatalf("the base given as a flag: exit %d, want 0\n%s", code, out)
	}

	// Judged from the cut's own commit, its write on the push path would refuse it.
	t.Setenv("CUT_BASE", "")
	code, out = r.judge()
	if code != 1 {
		t.Fatalf("the cut judged from its own commit: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, cut[:12])
}

func TestACommitOnMainAfterTheBuildIsRefusedFromTheBase(t *testing.T) {
	r := newTree(t)
	c := r.code("the build")
	r.pin(short(c), short(c))
	later := r.code("code the image lacks")
	r.write("docs/c.md", "after the code\n")
	base := r.commit("main's head")
	r.write("chart/Chart.yaml", "version: 1.0.1\n")
	r.write(catalogue, "{\"version\": \"1.0.1\"}\n")
	r.commit("chore(release): cut [skip ci]")

	t.Setenv("CUT_BASE", base)
	code, out := r.judge()
	if code != 1 {
		t.Fatalf("a build path changed on main after the build: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "REFUSED", c[:12], later[:12], "history of "+base[:12])
}

func TestAShortAndALongHashOfOneCommitAreOneImage(t *testing.T) {
	r := newTree(t)
	c := r.code("the build")
	r.pin(c, short(c))
	if code, out := r.judge(); code != 0 {
		t.Fatalf("the long and the short hash of one commit: exit %d, want 0\n%s", code, out)
	}
}

func TestABuildPathChangedAfterThePinIsRefused(t *testing.T) {
	for _, c := range []struct {
		path, text string
		refused    bool
	}{
		{"core/cmd/sovereign-ops/internal/release/build.go", "package release\n", true},
		{"core/go.mod", "module x\n", true},
		{workflowPath, workflowFixture + "# a changed build\n", true},
		{"core/cmd/other/main.go", "package main\n", false},
		{"core/go.sum", "x\n", false},
		{"docs/b.md", "a pull-request path, never a push path\n", false},
		// A path the workflow excludes with `!` is no push path.
		{"core/cmd/sovereign-ops/README.md", "excluded\n", false},
		{"products/catalyst/bootstrap/api/internal/provisioner/x.go", "package provisioner\n", true},
		{"products/catalyst/bootstrap/api/internal/catalog/catalog.go", "package catalog\n", true},
		// An earlier cut's commit on main: the catalogue it rewrites ages no image.
		{catalogue, "{\"version\": \"1.0.1\"}\n", false},
	} {
		t.Run(c.path, func(t *testing.T) {
			r := newTree(t)
			p := r.code("the build")
			r.pin(short(p), short(p))
			r.write(c.path, c.text)
			changed := r.commit("a change of " + c.path)
			code, out := r.judge()
			switch {
			case c.refused && code != 1:
				t.Fatalf("%s changed after the pin: exit %d, want 1\n%s", c.path, code, out)
			case c.refused:
				wants(t, out, p[:12], changed[:12])
			case code != 0:
				t.Fatalf("%s is no push path of the build: exit %d, want 0\n%s", c.path, code, out)
			}
		})
	}
}

func TestSitesThatDifferAreRefused(t *testing.T) {
	r := newTree(t)
	a := r.code("the first build")
	b := r.code("the second build")
	r.pin(short(b), short(a))
	code, out := r.judge()
	if code != 1 {
		t.Fatalf("sites that name two images: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "do not all name one image", "kit/slot.yaml:3 pins "+short(b), "chart/values.yaml:3 pins "+short(a))

	// A site whose pin line lost its mark is a site the build no longer pins.
	r.write("chart/values.yaml", "image:\n  tag: \""+short(b)+"\"\n")
	r.commit("an unmarked tag")
	code, out = r.judge()
	if code != 1 {
		t.Fatalf("a site without a pin line: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "chart/values.yaml has no pin line")

	// A site with two pin lines is refused, also when they name one image.
	r.write("chart/values.yaml", values(short(b))+values(short(b)))
	r.commit("a doubled pin line")
	code, out = r.judge()
	if code != 1 {
		t.Fatalf("a site with two pin lines: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "chart/values.yaml has 2 pin lines")
}

func TestAPinOutsideTheHistoryIsRefused(t *testing.T) {
	r := newTree(t)
	r.code("the build")
	r.git("checkout", "--quiet", "-b", "side")
	side := r.code("a build of a branch that never reached main")
	r.git("checkout", "--quiet", "main")
	r.pin(short(side), short(side))
	code, out := r.judge()
	if code != 1 {
		t.Fatalf("a pin of a commit outside HEAD's history: exit %d, want 1\n%s", code, out)
	}
	wants(t, out, "not in the history of", "the commit the cut starts from", side[:12])
}

func TestWhatCannotBeReadIsExitTwo(t *testing.T) {
	r := newTree(t)
	c := r.code("the build")
	r.pin(short(c), short(c))
	if code, out := r.judge("-workflow", ".github/workflows/none.yaml"); code != 2 {
		t.Errorf("a missing workflow: exit %d, want 2\n%s", code, out)
	}

	r.pin("0000000", "0000000")
	if code, out := r.judge(); code != 2 {
		t.Errorf("a pin that is no commit: exit %d, want 2\n%s", code, out)
	}

	r.pin(short(c), short(c))
	r.write(workflowPath, strings.Replace(workflowFixture, "kit/slot.yaml", "kit/gone.yaml", 1))
	r.commit("a site that does not exist")
	if code, out := r.judge(); code != 2 {
		t.Errorf("a site that does not exist: exit %d, want 2\n%s", code, out)
	}

	r.write(workflowPath, strings.Replace(workflowFixture, "  push:\n", "  merge_group:\n", 1))
	r.commit("no push paths")
	if code, out := r.judge(); code != 2 {
		t.Errorf("a workflow without push paths: exit %d, want 2\n%s", code, out)
	}

	// Push paths that match no commit measure nothing.
	r.write(workflowPath, "on:\n  push:\n    paths:\n      - 'nowhere/**'\njobs:\n  build:\n    steps:\n      - uses: ./.github/actions/deploy-bump\n        with:\n          paths: kit/slot.yaml chart/values.yaml\n")
	r.commit("push paths that match nothing")
	code, out := r.judge()
	if code != 2 {
		t.Errorf("push paths that match nothing: exit %d, want 2\n%s", code, out)
	}
	wants(t, out, "its paths match nothing")

	// Two steps that push a pin: which one pins the image is not known.
	r.write(workflowPath, workflowFixture+"      - name: Push the pin again\n        uses: ./.github/actions/deploy-bump\n        with:\n          paths: kit/slot.yaml\n")
	r.commit("two pin steps")
	code, out = r.judge()
	if code != 2 {
		t.Errorf("two deploy-bump steps: exit %d, want 2\n%s", code, out)
	}
	wants(t, out, "2 steps use the deploy-bump action")

	// A base that is no commit: the same pins pass from HEAD.
	r = newTree(t)
	c = r.code("the build")
	r.pin(short(c), short(c))
	if code, out := r.judge(); code != 0 {
		t.Fatalf("a current pin: exit %d, want 0\n%s", code, out)
	}
	code, out = r.judge("-base", "0000000")
	if code != 2 {
		t.Errorf("a base that is no commit: exit %d, want 2\n%s", code, out)
	}
	wants(t, out, "the base 0000000")
}

func TestTheWorkflowShapesAreRead(t *testing.T) {
	block := strings.Replace(workflowFixture, "paths: kit/slot.yaml chart/values.yaml", "paths: |\n            kit/slot.yaml\n            chart/values.yaml", 1)
	for name, text := range map[string]string{"inline": workflowFixture, "block": block} {
		lines := strings.Split(text, "\n")
		sites, err := pinSites(lines)
		if err != nil || strings.Join(sites, " ") != "kit/slot.yaml chart/values.yaml" {
			t.Errorf("%s: the sites read %q (%v)", name, sites, err)
		}
		if got := strings.Join(pushPaths(lines), " "); got != "core/cmd/sovereign-ops/** !core/cmd/sovereign-ops/README.md core/go.mod products/catalyst/bootstrap/api/internal/** "+workflowPath {
			t.Errorf("%s: the push paths read %q", name, got)
		}
	}
}

// root is the repository this package is in.
func root(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "..", "..")
}

func TestEverySiteOfTheRealWorkflowHasOnePinLine(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(root(t), workflowPath))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	if len(pushPaths(lines)) == 0 {
		t.Fatalf("%s: no push path is read", workflowPath)
	}
	sites, err := pinSites(lines)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sites {
		text, err := os.ReadFile(filepath.Clean(filepath.Join(root(t), s)))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, l := range strings.Split(string(text), "\n") {
			for _, re := range pinRE {
				if re.MatchString(l) {
					n++
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: %d pin lines, want 1", s, n)
		}
	}
}

// The files a cut writes are its lockstep sites (the table of release-cut) and the files of the
// charts it releases or whose held pins it applies (Chart.yaml, values, templates: a chart's
// folder). Of those, the ones on a push path of the real workflow must be exactly releaseOwned, and
// the image must not hold them: else the cut's own writes would be the code the guard judges.
func TestTheCutWritesNoPushPathButTheReleaseOwnedOnes(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(root(t), workflowPath))
	if err != nil {
		t.Fatal(err)
	}
	table, err := os.ReadFile(filepath.Join(root(t), "tools", "guards", "cmd", "release-cut", "sites.go"))
	if err != nil {
		t.Fatal(err)
	}
	entries := regexp.MustCompile(`\{"([a-z-]+)", "([^"]+)"\}`).FindAllStringSubmatch(string(table), -1)
	if len(entries) < 6 {
		t.Fatalf("release-cut/sites.go: %d lockstep sites read, want at least 6", len(entries))
	}
	files, err := git(root(t), append([]string{"ls-files", "--"}, pathspecs(pushPaths(strings.Split(string(data), "\n")))...)...)
	if err != nil {
		t.Fatal(err)
	}
	inChart := map[string]bool{}
	var chartDir func(string) bool
	chartDir = func(d string) bool {
		if d == "." || d == "/" || d == "" {
			return false
		}
		if v, ok := inChart[d]; ok {
			return v
		}
		_, err := os.Stat(filepath.Join(root(t), d, "Chart.yaml"))
		v := err == nil || chartDir(filepath.Dir(d))
		inChart[d] = v
		return v
	}
	var written []string
	n := 0
	for _, f := range strings.Split(files, "\n") {
		if f == "" {
			continue
		}
		n++
		hit := chartDir(filepath.Dir(f))
		for _, e := range entries {
			switch e[1] {
			case "generator":
			case "blueprint":
				hit = hit || filepath.Base(f) == e[2]
			default:
				hit = hit || f == e[2] || strings.HasPrefix(f, e[2]+"/")
			}
		}
		if hit {
			written = append(written, f)
		}
	}
	if n < 100 {
		t.Fatalf("%d files on the push paths of %s; the paths are not read", n, workflowPath)
	}
	if strings.Join(written, " ") != strings.Join(releaseOwned, " ") {
		t.Errorf("the files a cut writes on a push path of %s are %q; releaseOwned is %q", workflowPath, written, releaseOwned)
	}

	cf, err := os.ReadFile(filepath.Join(root(t), "core", "cmd", "sovereign-ops", "Containerfile"))
	if err != nil {
		t.Fatal(err)
	}
	copies := 0
	for _, l := range strings.Split(string(cf), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || f[0] != "COPY" || strings.HasPrefix(l, "COPY --from") {
			continue
		}
		copies++
		for _, src := range f[1 : len(f)-1] {
			if strings.HasPrefix(src, "--") {
				continue
			}
			s := strings.TrimSuffix(src, "/")
			for _, o := range releaseOwned {
				if s == "." || s == o || strings.HasPrefix(o, s+"/") {
					t.Errorf("the Containerfile copies %s, which holds %s: the image holds a file the cut writes", src, o)
				}
			}
		}
	}
	if copies == 0 {
		t.Fatal("the Containerfile: no COPY line is read")
	}
}

func TestTheCutRunsTheGuard(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(root(t), "scripts", "release-candidate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	i := strings.Index(text, "\nCUT_GUARDS='")
	if i < 0 {
		t.Fatal("scripts/release-candidate.sh: no CUT_GUARDS list")
	}
	list := text[i+len("\nCUT_GUARDS='"):]
	list = list[:strings.Index(list, "'")]
	for _, l := range strings.Split(list, "\n") {
		if l == "cd tools/guards && go run ./cmd/sovereign-ops-pin" {
			return
		}
	}
	t.Errorf("scripts/release-candidate.sh: CUT_GUARDS does not run the guard:\n%s", list)
}
