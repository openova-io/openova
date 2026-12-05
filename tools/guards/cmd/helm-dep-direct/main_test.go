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
	"time"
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
		`helm template x products/catalyst/chart --dependency-update`,
		`	render := exec.Command("helm", "template", "release", dir, "--namespace", "default", "--dependency-update")`,
		`    cmd = ["helm", "template", "lock", os.path.join(root, CHART), "--dependency-update", "--show-only", "x.yaml"]`,
		`        run: helm upgrade --install x chart --dependency-update=true`,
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
		`# helm template x products/catalyst/chart --dependency-update`,
		`echo "render it with --dependency-update"`,
		`helm template x chart --dependency-update-later`,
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
		{"D1 a render with --dependency-update in a Go tool", with(map[string]string{"tools/x/main.go": "package main\n\nfunc f() { exec.Command(\"helm\", \"template\", \"r\", dir, \"--dependency-update\") }\n"}), held, []string{"D1 tools/x/main.go"}},
		{"D1 a direct build in a chart test a workflow runs by its path", with(map[string]string{".github/workflows/w.yaml": "jobs:\n  j:\n    steps:\n      - run: bash platform/x/chart/tests/a.sh\n"}), held, []string{"D1 platform/x/chart/tests/a.sh"}},
		{"a chart test a workflow names only in a comment is not read", with(map[string]string{".github/workflows/w.yaml": "# bash platform/x/chart/tests/a.sh\njobs: {}\n"}), held, nil},
		{"a chart test a workflow names that is not in the tree runs nothing", with(map[string]string{".github/workflows/w.yaml": "jobs:\n  j:\n    steps:\n      - run: bash platform/y/chart/tests/gone.sh\n"}), held, nil},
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

// The tree holds every rule under its own allow-list: each line parses and names its
// reason, no file runs more than its line allows, no line allows more than its file runs
// (on the tree before scripts/helm-dep.sh this failed with 29 direct runs).
func TestTheTreeHoldsUnderItsAllowList(t *testing.T) {
	b, err := os.ReadFile("allowed.txt")
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := ParseAllowed(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	_, findings, err := Check(root, allowed)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Error(f)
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

// scriptCmd is scripts/helm-dep.sh of this tree with dir first on PATH and no waits, with
// no HELM_DEP_* or RUNNER_TEMP of the job that runs the test (no budget unless env gives
// one); env comes last and so wins.
func scriptCmd(t *testing.T, dir string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "..", filepath.FromSlash(Script)))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script, args...) // #nosec G204 -- the script of the tree under test
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HELM_DEP_") && !strings.HasPrefix(kv, "RUNNER_TEMP=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "HELM_DEP_WAITS=0 0 0 0", "HELM_BIN="), env...)
	return cmd
}

// runScript runs scriptCmd with the stand-in in dir; it returns stdout, stderr, the exit
// code and what the stand-in wrote to calls (the number of its calls).
func runScript(t *testing.T, dir, calls string, env []string, args ...string) (string, string, int, string) {
	t.Helper()
	cmd := scriptCmd(t, dir, env, args...)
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

// The timeout(1) branch: with HELM_DEP_TIMEOUT an attempt that does not answer is cut
// and retried. Without the branch the first attempt sleeps 30 s, passes, and is the only one.
func TestScriptCutsAnAttemptAtHelmDepTimeoutAndRetriesIt(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	body := "#!/bin/sh\nn=$(($(cat \"" + calls + "\" 2>/dev/null || echo 0) + 1))\necho \"$n\" > \"" + calls + "\"\n" +
		"[ \"$n\" -eq 1 ] && exec sleep 30\necho \"helm $*\"\n"
	if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(body), 0o700); err != nil { //nolint:gosec // G306: a stand-in helm the test runs, so executable
		t.Fatal(err)
	}
	began := time.Now()
	out, errs, code, n := runScript(t, dir, calls, []string{"HELM_DEP_TIMEOUT=1s"}, "build", "chart")
	if code != 0 || n != "2" || out != "helm dependency build chart\n" {
		t.Fatalf("exit %d after %s call(s), stdout %q, want 0 after 2\n%s", code, n, out, errs)
	}
	if !strings.Contains(errs, "failed (exit 124): no answer within 1s; next attempt in 0s") {
		t.Errorf("stderr does not name the attempt cut by HELM_DEP_TIMEOUT:\n%s", errs)
	}
	if d := time.Since(began); d > 20*time.Second {
		t.Errorf("took %s: the first attempt was not cut at 1s", d)
	}
}

func TestScriptRetriesAnIndexThatDidNotLandAndTooManyRequests(t *testing.T) {
	for _, failure := range []string{
		"Error: no cached repository for helm-manager-1067d9c6027b8c3f27b49e40521d64be96ea412858d8e45064fa44afd3966ddc found. (try 'helm repo update')",
		"Error: could not download https://charts.example.org/c-1.0.0.tgz: failed to fetch https://charts.example.org/c-1.0.0.tgz : 429 Too Many Requests",
	} {
		dir, calls := standIn(t, failure, 1, "1")
		_, errs, code, n := runScript(t, dir, calls, nil, "update", "chart")
		if code != 0 || n != "2" {
			t.Errorf("%s: exit %d after %s call(s), want 0 after 2\n%s", failure, code, n, errs)
		}
	}
}

// A download the server refused with a 4xx status other than 429 is not retried: the
// file is not there, and no wait brings it.
func TestScriptReturnsARefusedDownloadAtOnce(t *testing.T) {
	for _, status := range []string{"404 Not Found", "403 Forbidden"} {
		dir, calls := standIn(t, "Error: could not download https://charts.example.org/c-1.0.0.tgz: failed to fetch https://charts.example.org/c-1.0.0.tgz : "+status, 1, "all")
		_, errs, code, n := runScript(t, dir, calls, nil, "update", "chart")
		if code != 1 || n != "1" {
			t.Errorf("%s: exit %d after %s call(s), want 1 after 1\n%s", status, code, n, errs)
		}
		if !strings.Contains(errs, "refused a download with a 4xx status: not retried") {
			t.Errorf("%s: stderr does not say the refused download was not retried:\n%s", status, errs)
		}
	}
}

// The retries of one job share HELM_DEP_BUDGET, counted in $RUNNER_TEMP/helm-dep-retries
// (or HELM_DEP_ACCOUNT): each retried attempt adds a line; once the budget is spent a
// failed download is returned at once.
func TestScriptCountsItsRetriesInTheBudgetOfTheJob(t *testing.T) {
	temp := t.TempDir()
	account := filepath.Join(temp, "helm-dep-retries")
	dir, calls := standIn(t, fetch618, 1, "1 2")
	_, errs, code, n := runScript(t, dir, calls, []string{"RUNNER_TEMP=" + temp}, "build", "chart")
	if code != 0 || n != "3" {
		t.Fatalf("exit %d after %s call(s), want 0 after 3\n%s", code, n, errs)
	}
	if b, err := os.ReadFile(account); err != nil || strings.Count(string(b), "\n") != 2 { //nolint:gosec // G304: the path is the test's own account under its temp folder
		t.Errorf("the account under RUNNER_TEMP holds %q (%v), want one line for each of the 2 retries", b, err)
	}

	spent := filepath.Join(t.TempDir(), "spent")
	if err := os.WriteFile(spent, []byte("200\n100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, calls = standIn(t, fetch618, 1, "all")
	_, errs, code, n = runScript(t, dir, calls, []string{"HELM_DEP_ACCOUNT=" + spent, "HELM_DEP_BUDGET=240"}, "build", "chart")
	if code != 1 || n != "1" {
		t.Fatalf("exit %d after %s call(s) with the budget spent, want 1 after 1\n%s", code, n, errs)
	}
	if !strings.Contains(errs, "not retried: the retries of this job have cost 300s of HELM_DEP_BUDGET=240s") || !strings.HasSuffix(errs, fetch618+"\n") {
		t.Errorf("stderr does not name the spent budget and end with helm's error:\n%s", errs)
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
