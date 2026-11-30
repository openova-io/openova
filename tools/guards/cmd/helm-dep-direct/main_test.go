package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// write lays out a tree: each key a path relative to root, each value its content.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if p == Script {
			mode = 0o755
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDirectFindsEveryWayOfRunningIt(t *testing.T) {
	for _, l := range []string{
		`helm dependency build "${CHART}" >/dev/null`,
		`  if ! helm dependency build "$chart" >/dev/null 2>&1; then`,
		`    (cd "$dir" && helm dependency build >/dev/null 2>&1) || true`,
		`depout="$(timeout "${DEP_TIMEOUT}" helm dependency update "${chart}" 2>&1)" || deprc=$?`,
		`"$helm" dependency build --skip-refresh "${REPO_ROOT}/products/catalyst/chart" > /dev/null || {`,
		`  "${HELM}" dependency build --skip-refresh "${CHART_DIR}" > /dev/null`,
		`        run: helm dependency build platform/kyverno-policies/chart`,
		`          for i in 1 2 3 4 5; do helm dependency build platform/openbao/chart && break; done`,
		`helm dep up chart`,
		`  "${HELM}" dependency build --skip-refresh "${CHART_DIR}" > /dev/null || { echo "ERROR: helm dependency build failed" >&2; exit 2; }`,
		`helm --debug dependency update chart`,
		`	if out, err := exec.Command("helm", "dependency", "build", dir).CombinedOutput(); err != nil {`,
		`	if out, err := exec.Command(helmBin, "dependency", "build", dir).CombinedOutput(); err != nil {`,
		`	if _, err := e.cmd(nil, dir, extra, "helm", "dependency", "build"); err == nil {`,
		`        rc, _, e = run(["helm", "dependency", "update", chart], DEP_TIMEOUT, env)`,
		`                ['helm', 'dep', 'build'],`,
	} {
		if !Direct(l) {
			t.Errorf("not found as a direct run: %s", l)
		}
	}
}

func TestDirectIgnoresCommentsMessagesAndTheScript(t *testing.T) {
	for _, l := range []string{
		`# helm dependency build products/catalyst/chart`,
		`// helm dependency build runs before the render`,
		`echo "helm dependency build attempt $i failed; retrying"`,
		`              echo "▸ helm dependency build $c"`,
		`    echo "FAIL: helm dependency build failed for $chart — the chart cannot render,"`,
		`          fail "helm dependency build failed for $dir (every render of it below is invalid):`,
		`::error file=$rel_path,title=helm dependency build failed (GUARD 2 prerequisite)::Could not resolve`,
		`      - name: Helm dependency build`,
		`Last lines of \` + "`" + `helm dependency build\` + "`" + ` output:`,
		`		return nil, fmt.Errorf("the earlier ` + "`" + `helm dependency build` + "`" + ` of the fixture failed: %v", err)`,
		`		t.Fatalf("helm dependency build %s: %v\n%s", dir, err, out)`,
		`                    f"helm dependency build failed for {chart}: {r.stderr.strip()}"`,
		`            broken.append((chart, "helm dependency update failed: " + " ".join(dep.stderr.split())))`,
		`if args[:2] == ["dependency", "build"]:`,
		`helm dependency list "$c"`,
		`helm template x products/catalyst/chart --dependency-update`,
		`  HELM_BIN="${HELM}" "${REPO_ROOT}/scripts/helm-dep.sh" build --skip-refresh "${CHART_DIR}" > /dev/null || { echo "ERROR: helm dependency build '${CHART_DIR}' failed" >&2; exit 2; }`,
		`    (cd "$dir" && "$REPO_ROOT/scripts/helm-dep.sh" build >/dev/null 2>&1) || true`,
		`          HELM_DEP_TIMEOUT=90 scripts/helm-dep.sh build platform/openbao/chart`,
		`	if _, err := e.cmd(nil, dir, extra, filepath.Join(e.self, "scripts", "helm-dep.sh"), "build"); err == nil {`,
	} {
		if Direct(l) {
			t.Errorf("found as a direct run: %s", l)
		}
	}
}

func TestCheck(t *testing.T) {
	base := map[string]string{
		Script:                        "#!/bin/sh\n",
		"scripts/moved.sh":            "\"$ROOT/scripts/helm-dep.sh\" build chart\n",
		"scripts/held.sh":             "helm dependency build --skip-refresh products/catalyst/chart\n",
		"tests/e2e/elsewhere.sh":      "helm dependency build chart\n",
		"platform/x/chart/tests/a.sh": "helm dependency build ..\n",
		"tools/guards/cmd/helm-dep-direct/main_test.go": "helm dependency build fixture\n",
		"tools/guards/cmd/umbrella-deps/main_test.go":   "helm dependency build fixture\n",
		"tools/notes.md": "helm dependency build is what the script runs\n",
	}
	held := map[string]Allowance{"scripts/held.sh": {Runs: 1, Reason: "r"}}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			if v == "" {
				delete(m, k)
				continue
			}
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name    string
		files   map[string]string
		allowed map[string]Allowance
		want    []string // rule and path of each finding
	}{
		{"every build goes through the script or is allowed", with(nil), held, nil},
		{"D1 a new direct build in a script", with(map[string]string{"scripts/new.sh": "x\n(cd \"$c\" && helm dependency update)\n"}), held, []string{"D1 scripts/new.sh"}},
		{"D1 a new direct build in a workflow", with(map[string]string{".github/workflows/w.yaml": "jobs:\n  j:\n    steps:\n      - run: helm dependency build chart\n"}), held, []string{"D1 .github/workflows/w.yaml"}},
		{"D1 a new direct build in a Go tool", with(map[string]string{"tools/x/main.go": "package main\n\nfunc f() { exec.Command(\"helm\", \"dependency\", \"build\", dir) }\n"}), held, []string{"D1 tools/x/main.go"}},
		{"D1 a second run in an allowed file", with(map[string]string{"scripts/held.sh": "helm dependency build a\nhelm dependency build b\n"}), held, []string{"D1 scripts/held.sh"}},
		{"D1 a file the list does not name", with(nil), nil, []string{"D1 scripts/held.sh"}},
		{"D2 the list allows more than the file has", with(map[string]string{"scripts/held.sh": "\"$ROOT/scripts/helm-dep.sh\" build chart\n"}), held, []string{"D2 scripts/held.sh"}},
		{"D2 the list names a file that does not exist", with(map[string]string{"scripts/held.sh": ""}), held, []string{"D2 scripts/held.sh"}},
		{"D3 the script is missing", with(map[string]string{Script: ""}), held, []string{"D3 " + Script}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := write(t, c.files)
			_, findings, err := Check(root, c.allowed)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range findings {
				got = append(got, f.Rule+" "+f.Path)
			}
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("findings %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseAllowed(t *testing.T) {
	got, err := ParseAllowed(strings.NewReader("# comment\n\nscripts/a.sh 2 two builds of a file:// chart\n"))
	if err != nil || len(got) != 1 || got["scripts/a.sh"].Runs != 2 || got["scripts/a.sh"].Reason != "two builds of a file:// chart" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"scripts/a.sh 2\n", "scripts/a.sh two reason\n", "scripts/a.sh 0 reason\n", "scripts/a.sh 1 r\nscripts/a.sh 1 r\n"} {
		if _, err := ParseAllowed(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The tree's own allow-list parses and every line names its reason.
func TestTheAllowListOfTheTreeParses(t *testing.T) {
	b, err := os.ReadFile("allowed.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAllowed(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
}

// standIn writes a helm that counts its calls in a file beside it, prints its
// arguments and, on the calls listed in failOn, prints failure and exits with code.
func standIn(t *testing.T, failure string, code int, failOn string) (dir, calls string) {
	t.Helper()
	dir = t.TempDir()
	calls = filepath.Join(dir, "calls")
	body := `#!/bin/sh
n=$(($(cat "` + calls + `" 2>/dev/null || echo 0) + 1))
echo "$n" > "` + calls + `"
case " ` + failOn + ` " in
  *" $n "*|*" all "*) echo "` + failure + `" >&2; exit ` + strconv.Itoa(code) + ` ;;
esac
echo "helm $*"
`
	if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(body), 0o700); err != nil { //nolint:gosec // G306: a stand-in helm the test runs, so executable
		t.Fatal(err)
	}
	return dir, calls
}

// runScript runs scripts/helm-dep.sh of this tree with the stand-in first on PATH and
// no waits; it returns stdout, stderr, the exit code and the number of helm calls.
func runScript(t *testing.T, dir, calls string, env []string, args ...string) (string, string, int, string) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "..", filepath.FromSlash(Script)))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script, args...) // #nosec G204 -- the script of the tree under test
	cmd.Env = append(append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "HELM_DEP_WAITS=0 0 0 0", "HELM_BIN="), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	n, _ := os.ReadFile(calls) // #nosec G304 -- the stand-in's own counter
	return out.String(), errb.String(), code, strings.TrimSpace(string(n))
}

const fetch618 = "Error: could not download https://github.com/sigstore/helm-charts/releases/download/common-0.1.3/common-0.1.3.tgz: failed to fetch https://github.com/sigstore/helm-charts/releases/download/common-0.1.3/common-0.1.3.tgz : 618"

func TestScriptRetriesADownloadThatFailsTwice(t *testing.T) {
	dir, calls := standIn(t, fetch618, 1, "1 2")
	out, errs, code, n := runScript(t, dir, calls, nil, "build", "platform/x/chart", "--skip-refresh")
	if code != 0 || n != "3" {
		t.Fatalf("exit %d after %s call(s), want 0 after 3\n%s", code, n, errs)
	}
	if out != "helm dependency build platform/x/chart --skip-refresh\n" {
		t.Errorf("stdout %q: the last attempt's output with the arguments passed through", out)
	}
	for _, w := range []string{"attempt 1 of 5", "attempt 2 of 5", ": 618; next attempt in 0s"} {
		if !strings.Contains(errs, w) {
			t.Errorf("stderr does not say %q:\n%s", w, errs)
		}
	}
	if strings.Contains(errs, "attempt 3") {
		t.Errorf("stderr names an attempt that passed:\n%s", errs)
	}
}

func TestScriptFailsAfterFiveAttemptsWithTheLastExitCode(t *testing.T) {
	dir, calls := standIn(t, fetch618, 7, "all")
	_, errs, code, n := runScript(t, dir, calls, nil, "update", "platform/x/chart")
	if code != 7 || n != "5" {
		t.Fatalf("exit %d after %s call(s), want 7 after 5\n%s", code, n, errs)
	}
	if !strings.Contains(errs, "attempt 5 of 5") || !strings.Contains(errs, "no attempt left") || !strings.HasSuffix(errs, fetch618+"\n") {
		t.Errorf("stderr does not name the last attempt and end with its output:\n%s", errs)
	}
}

func TestScriptRetriesATimedOutAttempt(t *testing.T) {
	dir, calls := standIn(t, "", 124, "1")
	_, errs, code, n := runScript(t, dir, calls, nil, "build", "chart")
	if code != 0 || n != "2" {
		t.Fatalf("exit %d after %s call(s), want 0 after 2\n%s", code, n, errs)
	}
}

func TestScriptReturnsAFailureThatIsNotADownloadAtOnce(t *testing.T) {
	dir, calls := standIn(t, "Error: no repository definition for https://charts.example.org. Please add the missing repos via 'helm repo add'", 1, "all")
	_, errs, code, n := runScript(t, dir, calls, nil, "build", "chart")
	if code != 1 || n != "1" {
		t.Fatalf("exit %d after %s call(s), want 1 after 1\n%s", code, n, errs)
	}
	if !strings.Contains(errs, "not retried") {
		t.Errorf("stderr does not say the failure was not retried:\n%s", errs)
	}
}

func TestScriptRunsHelmBin(t *testing.T) {
	dir, calls := standIn(t, fetch618, 1, "1")
	empty := t.TempDir()
	_, errs, code, n := runScript(t, empty, calls, []string{"HELM_BIN=" + filepath.Join(dir, "helm")}, "build", "chart")
	if code != 0 || n != "2" {
		t.Fatalf("exit %d after %s call(s) of HELM_BIN, want 0 after 2\n%s", code, n, errs)
	}
}

func TestScriptRefusesAnotherCommand(t *testing.T) {
	dir, calls := standIn(t, "", 0, "")
	_, errs, code, n := runScript(t, dir, calls, nil, "list", "chart")
	if code != 2 || n != "" || !strings.Contains(errs, "usage:") {
		t.Fatalf("exit %d after %q call(s), want 2 and no call\n%s", code, n, errs)
	}
}
