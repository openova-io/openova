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

// verdict runs Check and returns "<rule> <where>" of each finding.
func verdict(t *testing.T, files map[string]string) []string {
	t.Helper()
	_, findings, err := Check(tree(t, files))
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
`

// action is the shape of the hold of .github/actions/deploy-bump/action.yaml: the
// paths input in the env, the array, the hold given the array, and the exit on a failure.
const action = `runs:
  using: composite
  steps:
    - id: run
      shell: bash
      env:
        DEPLOY_BUMP_PATHS: ${{ inputs.paths }}
      run: |
        set -euo pipefail
        paths=(${DEPLOY_BUMP_PATHS})
        # FND-143: release-cut hold appends the held pins to release/pending
        rc=0
        "${RUNNER_TEMP}/release-cut" hold -repo . -message "${message}" \
          -attempts 5 -- "${paths[@]}" > "${out}" || rc=$?
        cat "${out}"
        if [ "${rc}" -ne 0 ]; then
          echo "deploy-bump: release-cut hold exited ${rc}" >&2
          exit 1
        fi
`

func files(wf, vals string) map[string]string {
	return map[string]string{
		".github/workflows/build.yaml":        wf,
		HoldAction:                            action,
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
	}))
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
		HoldAction:                      action,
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
`

// TestGlob: each case edits globBuild (from -> to) or adds files, and names the findings.
func TestGlob(t *testing.T) {
	sed, paths, atSed := `pin/" platform/*/chart/values.yaml`, "            platform/*/chart/values.yaml\n", "P1 .github/workflows/build.yaml:8"
	for _, c := range []struct {
		name, from, to, want string
		extra                map[string]string
	}{
		{name: "the shape of the build"},
		{name: "P1 a second marked line in another chart", want: atSed, extra: map[string]string{"platform/dd/chart/values.yaml": values}},
		{name: "P1 two lines of one file", want: atSed, extra: map[string]string{"platform/cc/chart/values.yaml": values + "    tag: \"7654321\"  # catalyst-api pin\n"}},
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
		m := map[string]string{
			".github/workflows/build.yaml":         wf,
			HoldAction:                             action,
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

// TestP5Hold: a built image always gets an entry in the pending file (or, for the kit,
// its pin on main) only while the action every deploy-bump step uses runs the hold over
// its paths input and fails the step when the hold fails. Each case edits the action.
func TestP5Hold(t *testing.T) {
	const at = "P5 " + HoldAction
	hold := `"${RUNNER_TEMP}/release-cut" hold -repo . -message "${message}" \` + "\n"
	for _, c := range []struct{ name, from, to, want string }{
		{name: "the shape of the action"},
		{name: "a hold without || fails the step by set -e", from: " || rc=$?", to: ""},
		{name: "P5 the hold removed, its comment left", from: hold, to: `git push origin HEAD:main \` + "\n", want: at},
		{name: "P5 the hold commented out", from: hold, to: "# " + hold, want: at},
		{name: "P5 the hold not given the paths", from: ` -- "${paths[@]}"`, to: ` -- products/catalyst/chart/values.yaml`, want: at},
		{name: "P5 the array not made from the input", from: "paths=(${DEPLOY_BUMP_PATHS})", to: "paths=(products/catalyst/chart/values.yaml)", want: at},
		{name: "P5 the input not handed to the step", from: "DEPLOY_BUMP_PATHS: ${{ inputs.paths }}", to: "DEPLOY_BUMP_PATHS: ${{ inputs.commit-message }}", want: at},
		{name: "P5 a failure ignored", from: "|| rc=$?", to: "|| true", want: at},
		{name: "P5 rc kept and never failed on", from: "          exit 1\n", to: "          echo failed\n", want: at},
		{name: "P5 rc kept and exit 0", from: "exit 1", to: "exit 0", want: at},
		{name: "P5 the exit after the fi", from: "          exit 1\n        fi\n", to: "        fi\n        exit 1\n", want: at},
	} {
		if c.from != "" && !strings.Contains(action, c.from) {
			t.Fatalf("%s: %q is not in the action", c.name, c.from)
		}
		m := files(build, values)
		m[HoldAction] = strings.Replace(action, c.from, c.to, 1)
		if got := strings.Join(verdict(t, m), ","); got != c.want {
			t.Errorf("%s: findings %q, want %q", c.name, got, c.want)
		}
	}
	m := files(build, values)
	delete(m, HoldAction)
	if got := strings.Join(verdict(t, m), ","); got != at {
		t.Errorf("the action missing: findings %q, want %q", got, at)
	}
}

// TestP5ContinueOnError: a pin-writing step (the sed that moves a marked line, the
// deploy-bump step, the hold of the action) or its job never carries a
// continue-on-error other than false: the failure would pass the run while the pin is
// never written. Each case edits the build or the action.
func TestP5ContinueOnError(t *testing.T) {
	const marked, bump = "P5 platform/cc/chart/values.yaml:4", "P5 .github/workflows/build.yaml:"
	sedStep, bumpStep := "        env:\n          SHA_SHORT", "        uses: ./.github/actions/deploy-bump\n"
	for _, c := range []struct{ name, from, to, act, want string }{
		{name: "the shape of the build"},
		{name: "P5 the sed's step", from: sedStep, to: "        continue-on-error: true\n" + sedStep, want: marked},
		{name: "P5 the sed's step by an expression", from: sedStep, to: "        continue-on-error: ${{ github.event_name == 'push' }}\n" + sedStep, want: marked},
		{name: "false is no tolerance", from: sedStep, to: "        continue-on-error: false\n" + sedStep},
		{name: "a comment is no key", from: sedStep, to: "        # continue-on-error: true\n" + sedStep},
		{name: "P5 the deploy-bump step", from: bumpStep, to: bumpStep + "        continue-on-error: true # build on\n", want: bump + "13"},
		{name: "P5 the deploy-bump step, the key first", from: "      - name: Commit\n", to: "      - continue-on-error: true\n        name: Commit\n", want: bump + "14"},
		{name: "P5 the job", from: "  deploy:\n    steps:\n", to: "  deploy:\n    continue-on-error: true\n    steps:\n", want: bump + "14," + marked},
		{name: "another step may", from: "        run: echo done\n", to: "        continue-on-error: true\n        run: echo done\n"},
		{name: "P5 the hold's step in the action", act: "      continue-on-error: true\n", want: "P5 " + HoldAction},
	} {
		if c.from != "" && !strings.Contains(build, c.from) {
			t.Fatalf("%s: %q is not in the build", c.name, c.from)
		}
		m := files(strings.Replace(build, c.from, c.to, 1), values)
		m[HoldAction] = strings.Replace(action, "      shell: bash\n", "      shell: bash\n"+c.act, 1)
		if got := strings.Join(verdict(t, m), ","); got != c.want {
			t.Errorf("%s: findings %q, want %q", c.name, got, c.want)
		}
	}
	// A list written flush with its key: the job's key is still read.
	compact := "jobs:\n  k:\n    continue-on-error: true\n    steps:\n    - run: |\n        f=clusters/_template/bootstrap-kit/99-x.yaml\n" +
		"        sed -i \"s/^    tag: \\\"[0-9a-f]\\{7,40\\}\\\"  # x pin\\$/    tag: \\\"${SHA_SHORT}\\\"  # x pin/\" \"$f\"\n" +
		"    - uses: ./.github/actions/deploy-bump\n      with:\n        paths: clusters/_template/bootstrap-kit/99-x.yaml\n"
	m := map[string]string{
		".github/workflows/k.yaml": compact,
		HoldAction:                 action,
		"clusters/_template/bootstrap-kit/99-x.yaml": "spec:\n  values:\n    tag: \"1234567\"  # x pin\n",
	}
	if got, want := strings.Join(verdict(t, m), ","), "P5 .github/workflows/k.yaml:8,P5 clusters/_template/bootstrap-kit/99-x.yaml:3"; got != want {
		t.Errorf("a flush list: findings %q, want %q", got, want)
	}
	m[".github/workflows/k.yaml"] = strings.Replace(compact, "    continue-on-error: true\n", "", 1)
	if got := verdict(t, m); len(got) != 0 {
		t.Errorf("a flush list without the key: findings %v, want none", got)
	}
}

// kitBuild moves a marked pin line of a manifest of the kit, which main carries directly.
const kitBuild = `jobs:
  k:
    steps:
      - run: |
          f=clusters/_template/bootstrap-kit/99-x.yaml
          sed -i "s/^    tag: \"[0-9a-f]\{7,40\}\"  # x pin\$/    tag: \"${SHA_SHORT}\"  # x pin/" "$f"
      - uses: ./.github/actions/deploy-bump
        with:
          paths: clusters/_template/bootstrap-kit/99-x.yaml
`

// TestP5Kit: a marked line of the kit is held like a chart's (the hold writes it to main),
// so it needs the hold of the action and nothing else.
func TestP5Kit(t *testing.T) {
	m := map[string]string{
		".github/workflows/k.yaml": kitBuild,
		HoldAction:                 action,
		"clusters/_template/bootstrap-kit/99-x.yaml": "spec:\n  values:\n    tag: \"1234567\"  # x pin\n",
	}
	if got := verdict(t, m); len(got) != 0 {
		t.Fatalf("findings %v, want none", got)
	}
	delete(m, HoldAction)
	if got := strings.Join(verdict(t, m), ","); got != "P5 "+HoldAction {
		t.Fatalf("findings %q, want P5 at the action", got)
	}
}

// TestP5NotAChart: a marked line a build moves outside the values.yaml of a chart and
// outside the kit has no cut to release it and is not on main.
func TestP5NotAChart(t *testing.T) {
	wf := strings.ReplaceAll(build, "platform/cc/chart/values.yaml", "platform/cc/values.yaml")
	got := strings.Join(verdict(t, map[string]string{
		".github/workflows/build.yaml": wf,
		HoldAction:                     action,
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
