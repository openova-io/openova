package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The git fixture of scripts/chart-tests-pr-matrix.sh --self-test, file for
// file, plus three lines and one file for cases p and r: two charts with tests,
// one without, and files outside the charts that the tests name in the ways
// rule 2 tells apart.
var fixture = map[string]string{
	"platform/alpha/chart/Chart.yaml":          "version: 1.0.0\nappVersion: 1.0.0\nname: alpha\n",
	"platform/alpha/chart/templates/d.yaml":    "kind: Deployment\n",
	"platform/alpha/chart/tests/t.sh":          "#!/usr/bin/env bash\n",
	"products/umbrella/chart/Chart.yaml":       "version: 1.4.1400\nappVersion: 1.4.1400\nname: u\n",
	"products/umbrella/chart/templates/s.yaml": "kind: Service\n",
	"products/umbrella/chart/tests/t.sh":       "#!/usr/bin/env bash\ngrep -q x \"$REPO/core/pkg/shared/shared.go\"\n",
	"platform/notests/chart/Chart.yaml":        "version: 0.1.0\nname: notests\n",
	"platform/notests/chart/templates/c.yaml":  "kind: ConfigMap\n",
	"core/pkg/shared/shared.go":                "package shared\nconst X = \"x\"\n",
	"core/pkg/shared/other.go":                 "package shared\nconst Y = \"y\"\n",
	"core/pkg/shared/table.go":                 "package shared\nconst Z = \"z\"\n",
	"platform/alpha/chart/tests/names.sh": "#!/usr/bin/env bash\n# The contract is docs/RUNBOOKS.md section 4.5.\n" +
		"grep -q y \"$REPO/platform/alpha/README.md\"\ncmp \"$REPO/core/pkg/shared/table.go.golden\" \"$1\"\n" +
		"test -f \"$REPO/etc/today.env\"\n" +
		"grep -q z \"$REPO/platform/notests/chart/values.yaml\"\n",
	"products/umbrella/chart/tests/vars.sh": "#!/usr/bin/env bash\nvars=\"$REPO/tests/fixtures/variables\"\n. \"$vars/today.env\"\n" +
		"data=\"$REPO/tests/data/\"\ncat \"${data}seed.json\"\n",
	"docs/RUNBOOKS.md":                   "x\n",
	"README.md":                          "x\n",
	"platform/alpha/README.md":           "x\n",
	"tests/fixtures/variables/today.env": "x\n",
	"tests/fixtures/variables/other.env": "x\n",
	"tests/data/seed.json":               "x\n",
}

const (
	none     = `{"include":[]}`
	alpha    = `{"include":[{"path":"platform/alpha"}]}`
	umbrella = `{"include":[{"path":"products/umbrella"}]}`
)

// Cases a to l2 are the 16 cases of the script's --self-test, by its labels;
// h and h2 came with #10939 and i to l2 with #10979 (18 December). m to s are
// new, each for a part of a rule no case of the script held: m the byte before
// a name, n the order and the single listing, o a Chart.yaml diff without a
// content line, p the `/` after a folder, q a file name inside a longer name,
// r a chart file that a test of another chart names, s a whole path whose
// folder has one segment (no folder and name to fall back on).
var cases = []struct {
	id, label string
	edit      map[string]string
	chmod     string // a file whose mode becomes 0755
	want      string
}{
	{id: "a", label: "template-only edit selects the chart",
		edit: map[string]string{"platform/alpha/chart/templates/d.yaml": "kind: Deployment\n# edited\n"}, want: alpha},
	{id: "b", label: "version-only Chart.yaml bump selects nothing",
		edit: map[string]string{"products/umbrella/chart/Chart.yaml": "version: 1.4.1401\nappVersion: 1.4.1401\nname: u\n"}, want: none},
	{id: "c", label: "Chart.yaml edit beyond version: still selects the chart",
		edit: map[string]string{"products/umbrella/chart/Chart.yaml": "version: 1.4.1402\nappVersion: 1.4.1402\nname: u\ndependencies:\n  - name: x\n"}, want: umbrella},
	{id: "c2", label: "one-line non-version key in Chart.yaml still selects the chart",
		edit: map[string]string{"products/umbrella/chart/Chart.yaml": "version: 1.4.1404\nappVersion: 1.4.1404\nname: u\ndependencies: []\n"}, want: umbrella},
	{id: "d", label: "template edit + version bump still selects the chart",
		edit: map[string]string{
			"products/umbrella/chart/Chart.yaml":       "version: 1.4.1403\nappVersion: 1.4.1403\nname: u\n",
			"products/umbrella/chart/templates/s.yaml": "kind: Service\n# edited\n",
		}, want: umbrella},
	{id: "e", label: "tests-only edit still selects the chart (no regression)",
		edit: map[string]string{"platform/alpha/chart/tests/t.sh": "#!/usr/bin/env bash\n# edited\n"}, want: alpha},
	{id: "f", label: "chart without tests/ selects nothing",
		edit: map[string]string{"platform/notests/chart/templates/c.yaml": "kind: ConfigMap\n# edited\n"}, want: none},
	{id: "g", label: "non-chart change selects nothing",
		edit: map[string]string{"docs/x.md": "x\n"}, want: none},
	{id: "h", label: "a file a chart test names selects that chart",
		edit: map[string]string{"core/pkg/shared/shared.go": "package shared\nconst X = \"moved\"\n"}, want: umbrella},
	{id: "h2", label: "a file no chart test names selects nothing",
		edit: map[string]string{"core/pkg/shared/other.go": "package shared\nconst Y = \"moved\"\n"}, want: none},
	{id: "i", label: "a path named only in a comment selects nothing",
		edit: map[string]string{"docs/RUNBOOKS.md": "y\n"}, want: none},
	{id: "j", label: "a top-level file selects nothing",
		edit: map[string]string{"README.md": "y\n"}, want: none},
	{id: "j2", label: "a path a test reads on a code line selects the chart",
		edit: map[string]string{"platform/alpha/README.md": "y\n"}, want: alpha},
	{id: "k", label: "a path inside a longer path selects nothing",
		edit: map[string]string{"core/pkg/shared/table.go": "package shared\nconst Z = \"moved\"\n"}, want: none},
	{id: "l", label: "a folder and a file name on code lines select the chart",
		edit: map[string]string{"tests/fixtures/variables/today.env": "y\n"}, want: umbrella},
	{id: "l2", label: "a folder named without the file name selects nothing",
		edit: map[string]string{"tests/fixtures/variables/other.env": "y\n"}, want: none},
	// names.sh reads etc/today.env: c/today.env ends that path after a name byte.
	{id: "m", label: "a path that ends a longer path selects nothing",
		edit: map[string]string{"c/today.env": "y\n"}, want: none},
	{id: "n", label: "the changed charts come first, then the named ones, each once",
		edit: map[string]string{
			"products/umbrella/chart/templates/s.yaml": "kind: Service\n# edited\n",
			"core/pkg/shared/shared.go":                "package shared\nconst X = \"moved\"\n",
			"platform/alpha/README.md":                 "y\n",
		}, want: `{"include":[{"path":"products/umbrella"},{"path":"platform/alpha"}]}`},
	{id: "o", label: "a Chart.yaml mode change still selects the chart",
		chmod: "products/umbrella/chart/Chart.yaml", want: umbrella},
	{id: "p", label: "a folder followed by a slash and the file name select the chart",
		edit: map[string]string{"tests/data/seed.json": "y\n"}, want: umbrella},
	// vars.sh names tests/fixtures/variables and today.env, never day.env.
	{id: "q", label: "a folder and a name inside a longer name select nothing",
		edit: map[string]string{"tests/fixtures/variables/day.env": "y\n"}, want: none},
	// names.sh of alpha names the chart file; notests has no tests.
	{id: "r", label: "a chart file a test of another chart names selects nothing more",
		edit: map[string]string{"platform/notests/chart/values.yaml": "z\n"}, want: none},
	// names.sh reads etc/today.env; its folder etc has one segment.
	{id: "s", label: "a two-segment path a test names selects the chart",
		edit: map[string]string{"etc/today.env": "y\n"}, want: alpha},
}

func TestCases(t *testing.T) {
	dir := t.TempDir()
	g := gitIn(t, dir)
	g("init", "-q", "-b", "main")
	g("config", "user.email", "t@t.t")
	g("config", "user.name", "t")
	// A global commit.gpgsign=true would fail every fixture commit.
	g("config", "commit.gpgsign", "false")
	g("config", "tag.gpgsign", "false")
	g("config", "core.filemode", "true")
	write(t, dir, fixture)
	g("add", "-A")
	g("commit", "-qm", "base")
	base := strings.TrimSpace(g("rev-parse", "HEAD"))

	for _, c := range cases {
		t.Run(c.id+" "+c.label, func(t *testing.T) {
			g("checkout", "-q", "main")
			g("checkout", "-q", "-b", c.id)
			write(t, dir, c.edit)
			if c.chmod != "" {
				// #nosec G302 -- the case is a mode change: Git records it only when the file is executable
				if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(c.chmod)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			g("add", "-A")
			g("commit", "-qm", c.id)
			// No -head: the matrix is the work tree's HEAD, the default.
			var out, errw bytes.Buffer
			if code := run([]string{"-base", base, "-root", dir}, &out, &errw); code != 0 {
				t.Fatalf("exit %d: %s", code, errw.String())
			}
			if got := strings.TrimSpace(out.String()); got != c.want {
				t.Errorf("want %s\n got %s", c.want, got)
			}
		})
	}

	// A diff git cannot compute is an error, never an empty matrix: an empty
	// matrix is a green gate that ran no suite.
	t.Run("an unknown base is an error, not an empty matrix", func(t *testing.T) {
		var out, errw bytes.Buffer
		if code := run([]string{"-base", "no-such-ref", "-root", dir}, &out, &errw); code != 2 || out.Len() != 0 {
			t.Errorf("exit %d, out %q: want exit 2 and no matrix", code, out.String())
		}
	})
}

func TestUsage(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "-base is required"},
		{[]string{"-head", "HEAD"}, "-base is required"},
		{[]string{"-base", "HEAD", "extra"}, `unexpected argument "extra"`},
		{[]string{"-nope"}, "flag provided but not defined: -nope"},
	} {
		var out, errw bytes.Buffer
		code := run(c.args, &out, &errw)
		if code != 2 || out.Len() != 0 || !strings.Contains(errw.String(), c.want) {
			t.Errorf("%q: exit %d, out %q, err %q: want exit 2, no output and %q", c.args, code, out.String(), errw.String(), c.want)
		}
	}
}

func TestWhole(t *testing.T) {
	for _, c := range []struct {
		line, t    string
		slashAfter bool
		want       bool
	}{
		{`grep -q x "$REPO/core/x.go"`, "core/x.go", false, true},
		{`cmp "$REPO/core/x.go.golden"`, "core/x.go", false, false},
		{`ls core/x.go/y`, "core/x.go", false, false},
		{`d="$repo/tests/fixtures"`, "tests/fixtures", true, true},
		{`ls tests/fixtures/a`, "tests/fixtures", true, true},
		{`ls mytests/fixtures`, "tests/fixtures", true, false},
		// The first occurrence is inside a longer name, the second stands whole.
		{`a/b.go.golden a/b.go`, "a/b.go", false, true},
		{`core/x.go`, "core/x.go", false, true},
		{`anything`, "", false, false},
	} {
		if got := whole(c.line, c.t, c.slashAfter); got != c.want {
			t.Errorf("whole(%q, %q, %v) = %v, want %v", c.line, c.t, c.slashAfter, got, c.want)
		}
	}
}

func gitIn(t *testing.T, dir string) func(args ...string) string {
	return func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput() // #nosec G204 -- git with the test's own arguments in its temporary folder
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, s := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
