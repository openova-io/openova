package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tree writes files (repository path -> content) under a new root.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// verdict runs Check with no deferred chart and returns "<rule> <where>" of each finding.
func verdict(t *testing.T, files map[string]string) []string {
	t.Helper()
	return verdictDeferred(t, files, nil)
}

func verdictDeferred(t *testing.T, files, deferred map[string]string) []string {
	t.Helper()
	_, findings, err := Check(tree(t, files), deferred)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, f.Rule+" "+f.Where)
	}
	return got
}

const values = `cloudController:
  image:
    repository: "ghcr.io/openova-io/openova/catalyst-api"
    tag: "9b60783"  # catalyst-api pin
  memberSelector: "x"
other:
  image:
    tag: "1234567"
`

// build is the shape of the deploy step of catalyst-build.yaml: a shell variable, the
// count check, the sed, the read-back, and a deploy-bump step with a paths: block.
const build = `jobs:
  deploy:
    steps:
      - name: Update SHA tags
        env:
          SHA_SHORT: ${{ steps.vars.outputs.sha_short }}
        run: |
          v="platform/cc/chart/values.yaml"
          test "$(grep -c '^    tag: "[0-9a-f]\{7,40\}"  # catalyst-api pin$' "$v")" = 1
          sed -i "s/^    tag: \"[0-9a-f]\{7,40\}\"  # catalyst-api pin\$/    tag: \"${SHA_SHORT}\"  # catalyst-api pin/" "$v"
          grep -x "    tag: \"${SHA_SHORT}\"  # catalyst-api pin" "$v"
      - name: Commit
        uses: ./.github/actions/deploy-bump
        with:
          paths: |
            products/catalyst/chart/values.yaml
            platform/cc/chart/values.yaml
          commit-message: "deploy"
      - name: After
        run: echo done
` + release

// release is the shape of the dispatch at the end of catalyst-build.yaml.
const release = `      - name: Trigger blueprint-release for the chart bump
        if: steps.bump_chart_version.outputs.pushed == 'true'
        run: |
          gh workflow run blueprint-release.yaml \
            --repo "${{ github.repository }}" \
            --ref main \
            -f blueprint=catalyst \
            -f tree=products
          gh workflow run blueprint-release.yaml \
            --repo "${{ github.repository }}" \
            --ref main \
            -f blueprint=cc \
            -f tree=platform
`

func files(wf, vals string) map[string]string {
	return map[string]string{
		".github/workflows/build.yaml":        wf,
		"platform/cc/chart/values.yaml":       vals,
		"products/catalyst/chart/values.yaml": "image:\n  tag: \"abc\"\n",
		"docs/notes.yaml":                     "x: 1  # catalyst-api pin\n",
	}
}

func TestPassesOnTheShapeOfTheBuild(t *testing.T) {
	if got := verdict(t, files(build, values)); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

func TestP1MarkerRemovedMatchesNoLine(t *testing.T) {
	vals := strings.Replace(values, `  # catalyst-api pin`, ``, 1)
	got := verdict(t, files(build, vals))
	if len(got) != 1 || got[0] != "P1 .github/workflows/build.yaml:10" {
		t.Fatalf("findings %v, want P1 at the sed", got)
	}
}

func TestP1PatternMatchesTwoLines(t *testing.T) {
	vals := values + "    tag: \"7654321\"  # catalyst-api pin\n"
	got := verdict(t, files(build, vals))
	if len(got) != 1 || got[0] != "P1 .github/workflows/build.yaml:10" {
		t.Fatalf("findings %v, want P1 at the sed", got)
	}
}

func TestP1UnresolvedFileArgument(t *testing.T) {
	wf := strings.Replace(build, `# catalyst-api pin/" "$v"`, `# catalyst-api pin/" "$w"`, 1)
	got := verdict(t, files(wf, values))
	want := []string{"P1 .github/workflows/build.yaml:10", "P3 platform/cc/chart/values.yaml:4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("findings %v, want %v", got, want)
	}
}

func TestP2FileNotCommitted(t *testing.T) {
	wf := strings.Replace(build, "            platform/cc/chart/values.yaml\n", "", 1)
	got := verdict(t, files(wf, values))
	if len(got) != 1 || got[0] != "P2 .github/workflows/build.yaml:10" {
		t.Fatalf("findings %v, want P2 at the sed", got)
	}
}

func TestP2PathsOfAnotherStepDoNotCount(t *testing.T) {
	// The paths: of the push trigger is not a commit.
	wf := "on:\n  push:\n    paths:\n      - platform/cc/chart/values.yaml\n" + strings.Replace(build, "            platform/cc/chart/values.yaml\n", "", 1)
	got := verdict(t, files(wf, values))
	if len(got) != 1 || !strings.HasPrefix(got[0], "P2 ") {
		t.Fatalf("findings %v, want one P2", got)
	}
}

func TestP3MarkedLineWithoutSed(t *testing.T) {
	wf := strings.Replace(build, "          sed -i \"s/^    tag: \\\"[0-9a-f]\\{7,40\\}\\\"  # catalyst-api pin\\$/    tag: \\\"${SHA_SHORT}\\\"  # catalyst-api pin/\" \"$v\"\n", "", 1)
	if wf == build {
		t.Fatal("the fixture did not remove the sed")
	}
	_, findings, err := Check(tree(t, map[string]string{
		".github/workflows/build.yaml":  wf,
		".github/workflows/other.yaml":  "      - uses: ./.github/actions/deploy-bump\n        with:\n          paths: a.yaml\nrun: |\n  sed -i \"s/^x: [0-9]\\$/x: 1/\" a.yaml\n",
		"a.yaml":                        "x: 0\n",
		"platform/cc/chart/values.yaml": values,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Rule != "P3" || findings[0].Where != "platform/cc/chart/values.yaml:4" {
		t.Fatalf("findings %v, want P3 at the marked line", findings)
	}
}

func TestP3CommentLinesAreNotMarks(t *testing.T) {
	vals := values + "  # this comment ends with the catalyst-api pin\n"
	if got := verdict(t, files(build, vals)); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

func TestEnvVariableAndInlinePaths(t *testing.T) {
	wf := `env:
  POSTGRES_VALUES: platform/pg/chart/values.yaml
jobs:
  b:
    steps:
      - run: |
          sed -i "s/^    tag: \"[0-9a-f]\{0,40\}\"  # probe pin\$/    tag: \"${SHA_SHORT}\"  # probe pin/" "${POSTGRES_VALUES}"
      - uses: ./.github/actions/deploy-bump
        with:
          paths: |
            ${{ env.POSTGRES_VALUES }}
      - run: gh workflow run blueprint-release.yaml --ref main -f blueprint=pg
  c:
    steps:
      - run: |
          f=kit/12b.yaml
          sed -i "s/^      newTag: [0-9a-f]\{7,40\}\$/      newTag: ${SHA_SHORT}/" "$f"
      - uses: ./.github/actions/deploy-bump
        with:
          paths: kit/12b.yaml other.yaml
`
	got := verdict(t, map[string]string{
		".github/workflows/b.yaml":      wf,
		"platform/pg/chart/values.yaml": "x:\n    tag: \"\"  # probe pin\n",
		"kit/12b.yaml":                  "images:\n  - name: x\n      newTag: abc1234\n",
	})
	if len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
}

// globBuild is the shape of the step of catalyst-build.yaml since the rewrite names
// no provider: an unquoted glob as the sed's file and the same glob in paths:.
const globBuild = `jobs:
  deploy:
    steps:
      - name: Update SHA tags
        run: |
          n="$(grep -h '^    tag: "[0-9a-f]\{7,40\}"  # catalyst-api pin$' platform/*/chart/values.yaml | wc -l)"
          test "$n" = 1
          sed -i "s/^    tag: \"[0-9a-f]\{7,40\}\"  # catalyst-api pin\$/    tag: \"${SHA_SHORT}\"  # catalyst-api pin/" platform/*/chart/values.yaml
      - name: Commit
        uses: ./.github/actions/deploy-bump
        with:
          paths: |
            products/catalyst/chart/values.yaml
            platform/*/chart/values.yaml
          commit-message: "deploy"
` + release

// ccDispatch is the release of the chart globBuild moves the pin of.
const ccDispatch = `          gh workflow run blueprint-release.yaml \
            --repo "${{ github.repository }}" \
            --ref main \
            -f blueprint=cc \
            -f tree=platform
`

// pinnedDispatch releases the chart a `grep -l` of the glob reads, as catalyst-build does.
var pinnedDispatch = "          pinned=\"$(grep -l '  # catalyst-api pin$' platform/*/chart/values.yaml | cut -d/ -f2)\"\n" +
	strings.Replace(ccDispatch, "-f blueprint=cc ", `-f blueprint="${pinned}" `, 1)

// TestGlob: each case edits globBuild (from -> to) or adds files, and names the findings.
func TestGlob(t *testing.T) {
	sed, paths, atSed := `pin/" platform/*/chart/values.yaml`, "            platform/*/chart/values.yaml\n", "P1 .github/workflows/build.yaml:8"
	for _, c := range []struct {
		name, from, to, want string
		extra                map[string]string
		above                bool // the release of cc moves to a step above the sed
	}{
		{name: "the shape of the build"},
		{name: "P1 a second marked line in another chart", want: atSed + ",P5 platform/dd/chart/values.yaml:4", extra: map[string]string{"platform/dd/chart/values.yaml": values}},
		{name: "P1 two lines of one file", want: atSed, extra: map[string]string{"platform/cc/chart/values.yaml": values + "    tag: \"7654321\"  # catalyst-api pin\n"}},
		{name: "P5 the dispatch removed", from: ccDispatch, want: "P5 platform/cc/chart/values.yaml:4"},
		{name: "P5 the dispatch names another chart", from: "-f blueprint=cc ", to: "-f blueprint=cd ", want: "P5 platform/cc/chart/values.yaml:4"},
		{name: "P5 the dispatch names another tree", from: "-f blueprint=cc \\\n            -f tree=platform", to: "-f blueprint=cc \\\n            -f tree=products", want: "P5 platform/cc/chart/values.yaml:4"},
		{name: "a blueprint read from the marked files of the glob", from: ccDispatch, to: pinnedDispatch},
		{name: "P5 the blueprint read from another glob", from: ccDispatch, to: strings.Replace(pinnedDispatch, "platform/*/chart", "products/*/chart", 1), want: "P5 platform/cc/chart/values.yaml:4"},
		{name: "P5 the blueprint variable never assigned", from: ccDispatch, to: strings.Replace(pinnedDispatch, "pinned=", "other=", 1), want: "P5 platform/cc/chart/values.yaml:4"},
		{name: "a dispatch without a tree is platform", from: "-f blueprint=cc \\\n            -f tree=platform", to: "-f blueprint=cc"},
		{name: "P5 the dispatch above the sed", from: ccDispatch, to: "", want: "P5 platform/cc/chart/values.yaml:4", above: true},
		{name: "P1 no line in all", want: atSed, extra: map[string]string{"platform/cc/chart/values.yaml": strings.Replace(values, `  # catalyst-api pin`, ``, 1)}},
		{name: "P1 reaches no file", from: sed, to: `pin/" platform/*/kit/values.yaml`, want: atSed + ",P3 platform/cc/chart/values.yaml:4"},
		{name: "a quoted glob is not expanded", from: sed, to: `pin/" "platform/*/chart/values.yaml"`, want: atSed + ",P3 platform/cc/chart/values.yaml:4"},
		{name: "P2 paths name neither the glob nor the file", from: paths, to: "            platform/other/chart/values.yaml\n", want: "P2 .github/workflows/build.yaml:8"},
		{name: "a literal path covers its file", from: paths, to: "            platform/cc/chart/values.yaml\n"},
		{name: "P3 marked line outside the glob", want: "P3 platform/cc/chart/sub/values.yaml:4", extra: map[string]string{"platform/cc/chart/sub/values.yaml": values}},
	} {
		wf := globBuild
		if c.from != "" && !strings.Contains(wf, c.from) {
			t.Fatalf("%s: %q is not in globBuild", c.name, c.from)
		}
		wf = strings.Replace(wf, c.from, c.to, 1)
		if c.above {
			step := "      - name: Update SHA tags\n"
			wf = strings.Replace(wf, step, "      - name: Early release\n        run: |\n"+ccDispatch+step, 1)
		}
		m := map[string]string{
			".github/workflows/build.yaml":         wf,
			"platform/cc/chart/values.yaml":        values,
			"platform/other/chart/values.yaml":     "image:\n  tag: \"1234567\"\n",
			"platform/cc/chart/sub/values.yaml":    "x: 1\n",
			"platform/cc/chart/values.schema.yaml": "x: 1\n",
		}
		for k, v := range c.extra {
			m[k] = v
		}
		if got := strings.Join(verdict(t, m), ","); got != c.want {
			t.Errorf("%s: findings %q, want %q", c.name, got, c.want)
		}
	}
}

// TestP5Deferred: a chart of the deferred list is left only while the workflow it names
// moves it; an entry no workflow moves is a finding, so the list only shrinks.
func TestP5Deferred(t *testing.T) {
	const cc, wf = "platform/cc/chart/values.yaml", ".github/workflows/build.yaml"
	undispatched := strings.Replace(build, "            -f blueprint=cc \\\n", "            -f blueprint=zz \\\n", 1)
	if undispatched == build {
		t.Fatal("the fixture did not remove the release of cc")
	}
	for _, c := range []struct {
		name, wf string
		deferred map[string]string
		want     string
	}{
		{name: "a deferred chart is left", wf: undispatched, deferred: map[string]string{cc: wf}},
		{name: "P5 the same chart not deferred", wf: undispatched, want: "P5 " + cc + ":4"},
		{name: "P5 deferred for another workflow", wf: undispatched, deferred: map[string]string{cc: ".github/workflows/other.yaml"}, want: "P5 " + cc + ":4,P5 .github/workflows/other.yaml"},
		{name: "P5 a stale entry", wf: build, deferred: map[string]string{"platform/zz/chart/values.yaml": wf}, want: "P5 " + wf},
	} {
		if got := strings.Join(verdictDeferred(t, files(c.wf, values), c.deferred), ","); got != c.want {
			t.Errorf("%s: findings %q, want %q", c.name, got, c.want)
		}
	}
}

// TestP5NotAChart: a marked line a build moves outside the values.yaml of a chart has no
// release to publish it.
func TestP5NotAChart(t *testing.T) {
	wf := strings.ReplaceAll(build, "platform/cc/chart/values.yaml", "platform/cc/values.yaml")
	got := strings.Join(verdict(t, map[string]string{
		".github/workflows/build.yaml": wf,
		"platform/cc/values.yaml":      values,
	}), ",")
	if got != "P5 platform/cc/values.yaml:4" {
		t.Fatalf("findings %q, want P5 at the marked line", got)
	}
}

func TestP4NoSedIsExitTwo(t *testing.T) {
	root := tree(t, map[string]string{".github/workflows/a.yaml": "jobs: {}\n"})
	var out, errb bytes.Buffer
	if code := run([]string{"--root", root}, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "P4") {
		t.Fatalf("stderr %q does not name P4", errb.String())
	}
}

func TestRunExitCodes(t *testing.T) {
	// The repository's deferred charts are not in the fixture tree.
	defer func(d map[string]string) { Deferred = d }(Deferred)
	Deferred = nil
	var out, errb bytes.Buffer
	if code := run([]string{"--root", tree(t, files(build, values))}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, want 0: %s%s", code, out.String(), errb.String())
	}
	out.Reset()
	vals := strings.Replace(values, `  # catalyst-api pin`, ``, 1)
	if code := run([]string{"--root", tree(t, files(build, vals))}, &out, &errb); code != 1 {
		t.Fatalf("exit %d, want 1: %s", code, out.String())
	}
	if code := run([]string{"--root", filepath.Join(t.TempDir(), "absent")}, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2 on an absent tree", code)
	}
}

func TestBRE(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`^    tag: "[0-9a-f]\{7,40\}"  # catalyst-api pin$`, `^    tag: "[0-9a-f]{7,40}"  # catalyst-api pin$`},
		{`^a+b?c|d(e){2}$`, `^a\+b\?c\|d\(e\)\{2\}$`},
		{`^x\(y\)\+\.z$`, `^x(y)+\.z$`},
		{`a^b$c`, `a\^b\$c`},
		{`^*a`, `^\*a`},
		{`[]a\]x`, `[]a\\]x`},
	} {
		got, err := bre(c.in)
		if err != nil || got != c.want {
			t.Errorf("bre(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := bre(`a\1`); err == nil {
		t.Error("a back reference is not refused")
	}
}

func TestShellQuoted(t *testing.T) {
	body, rest, err := shellQuoted(`s/^a \"b\" \$x\\y\{1\}\$/c/" "$v"`)
	if err != nil {
		t.Fatal(err)
	}
	if body != `s/^a "b" $x\y\{1\}$/c/` || rest != ` "$v"` {
		t.Fatalf("body %q rest %q", body, rest)
	}
}
