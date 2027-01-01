package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tree writes a checkout with the given files and a module tools/guards that has the
// command hello.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	all := map[string]string{
		"tools/guards/go.mod":               "module example.test/guards\n\ngo 1.22\n",
		"tools/guards/cmd/hello/main.go":    "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\nfunc main() { fmt.Println(\"hello\", os.Args[1:]) }\n",
		workflow:                            workflowText,
		"tools/guards/manifests/hello.json": `{"holds": "it greets", "steps": [{"name": "check", "run": ["hello world > \"$RUNNER_TEMP/hello\""]}]}`,
	}
	for f, text := range files {
		all[f] = text
	}
	for f, text := range all {
		if text == "" {
			continue
		}
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("RUNNER_TEMP", t.TempDir())
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "output"))
	t.Setenv("GITHUB_STEP_SUMMARY", filepath.Join(t.TempDir(), "summary"))
	t.Setenv("GITHUB_EVENT_NAME", "")
	return root
}

func start(t *testing.T, root string, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), append([]string{"-root", root}, args...), &out, &out)
	return code, out.String()
}

func want(t *testing.T, code, wantCode int, out string, parts ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("exit %d, want %d\n%s", code, wantCode, out)
	}
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("the output lacks %q:\n%s", p, out)
		}
	}
}

func script(steps string) string { return `{"holds": "x", "steps": [` + steps + `]}` }

func TestAGreenTree(t *testing.T) {
	root := tree(t, map[string]string{
		"tools/guards/internal/a/below/a.go":      "package a\n",
		"tools/guards/internal/a/below/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
		"tools/guards/manifests/s.json":           script(`{"name": "check", "run": ["test -f tools/guards/go.mod", "test \"$PWD\" = \"$GITHUB_WORKSPACE\""]}`),
	})
	code, out := start(t, root)
	want(t, code, 0, out, "ok ", "hello | check", "internal/a | tests", "s | check", "3 steps in", "every guard is green\n")
	if b, _ := os.ReadFile(os.Getenv("RUNNER_TEMP") + "/hello"); string(b) != "hello [world]\n" {
		t.Errorf("the built command wrote %q", b)
	}
	if b, _ := os.ReadFile(os.Getenv("GITHUB_OUTPUT")); string(b) != "verdict=every guard is green\n" {
		t.Errorf("GITHUB_OUTPUT holds %q", b)
	}
	code, out = start(t, root, "-list")
	want(t, code, 0, out, "hello: it greets\ns: x\n")
}

// TestMain is also the command itself: TestTheBoundOfTheJob starts this program again as
// run-all, because the bound of a job reaches it in the environment of its process.
func TestMain(m *testing.M) {
	if root := os.Getenv("RUN_ALL_ROOT"); root != "" {
		os.Exit(run(context.Background(), []string{"-root", root, "-only", "s", "-limit", "1m"}, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// A job with a bound runs that many steps at the same time, whatever the machine has. Each
// step says it is in, waits until as many as the bound were in at once, notes how many it
// sees, waits for one more that must not come, notes again and leaves. A round of fewer
// steps at a time does not open the door and ends at its limit.
func TestTheBoundOfTheJob(t *testing.T) {
	for _, bound := range []int{2, 3} {
		t.Run(strconv.Itoa(bound), func(t *testing.T) {
			var steps []string
			for i := range 3 * bound {
				steps = append(steps, fmt.Sprintf(`{"name": "%d", "env": {"D": "$RUNNER_TEMP"}, "run": [
					"count() { n=$(ls \"$D/in\" | wc -l); echo \"$n\" >> \"$D/seen\"; }",
					"mkdir -p \"$D/in\"", "touch \"$D/in/%d\"",
					"until [ -e \"$D/open\" ]; do count; if [ \"$n\" -ge %d ]; then touch \"$D/open\"; fi; sleep 0.05; done",
					"sleep 0.5", "count", "rm \"$D/in/%d\""]}`, i, i, bound, i))
			}
			root := tree(t, map[string]string{"tools/guards/manifests/s.json": script(strings.Join(steps, ","))})
			c := exec.Command(os.Args[0]) // #nosec G204 -- this program
			c.Env = append(os.Environ(), "RUN_ALL_ROOT="+root, "GOMAXPROCS="+strconv.Itoa(bound))
			b, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, b)
			}
			want(t, 0, 0, string(b), fmt.Sprintf("%d steps, %d at a time\n", 3*bound, bound))
			seen, err := os.ReadFile(filepath.Join(os.Getenv("RUNNER_TEMP"), "seen"))
			if err != nil {
				t.Fatal(err)
			}
			most := 0
			for _, f := range strings.Fields(string(seen)) {
				n, err := strconv.Atoi(f)
				if err != nil {
					t.Fatal(err)
				}
				most = max(most, n)
			}
			if most != bound {
				t.Errorf("%d steps ran at the same time under a bound of %d", most, bound)
			}
		})
	}
}

// Every way a guard can be red: the check, a test, a script that ends in the middle, a
// command that does not compile, a step that hangs. The green ones run all the same.
func TestARedGuardIsNamedWithItsOutputAndHidesNoOther(t *testing.T) {
	root := tree(t, map[string]string{
		"tools/guards/cmd/broken/main.go":      "package main\n\nfunc main() { undefined() }\n",
		"tools/guards/manifests/broken.json":   `{"holds": "x", "steps": [{"name": "check", "run": ["broken"]}]}`,
		"tools/guards/cmd/tested/main.go":      "package main\n\nfunc main() {}\n",
		"tools/guards/cmd/tested/main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestIt(t *testing.T) { t.Fatal(\"the rule is dead\") }\n",
		"tools/guards/manifests/tested.json":   `{"elsewhere": "it is a helper"}`,
		"tools/guards/manifests/count.json":    script(`{"name": "self-test", "run": ["true"]}, {"name": "check", "run": ["echo first line", "false", "echo never"]}`),
		"tools/guards/manifests/hang.json":     script(`{"name": "check", "run": ["sleep 60 & sleep 60"]}`),
		"tools/guards/manifests/after-x.json":  script(`{"name": "check", "run": ["true"], "after": ["count | check"]}`),
	})
	t0 := time.Now()
	code, out := start(t, root, "-limit", "8s")
	want(t, code, 1, out, "==== RED count | check", "first line\nrun-all: exit status 1\n", "the rule is dead", "undefined: undefined",
		"did not end within 8s", "after-x | check", "\nRED: broken | count | go-build | hang | tested\n")
	for _, no := range []string{"never", "RED count | self-test", "RED hello"} {
		if strings.Contains(out, no) {
			t.Errorf("the output holds %q:\n%s", no, out)
		}
	}
	if d := time.Since(t0); d > 50*time.Second {
		t.Errorf("a hanging step held the round for %s", d)
	}
	if b, _ := os.ReadFile(os.Getenv("GITHUB_OUTPUT")); string(b) != "verdict=RED: broken | count | go-build | hang | tested\n" {
		t.Errorf("GITHUB_OUTPUT holds %q", b)
	}
}

// A test that hangs is ended by the limit of the round and named by run-all; its step is not
// ended first, which would name the step alone.
func TestATestThatHangsIsEndedAndNamed(t *testing.T) {
	root := tree(t, map[string]string{
		"tools/guards/cmd/hello/main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestFirst(t *testing.T) {}\n\n" +
			"func TestHangs(t *testing.T) { <-make(chan int, 1) }\n",
	})
	code, out := start(t, root, "-limit", "5s")
	want(t, code, 1, out, "==== RED hello | tests", "\nrun-all: TestHangs was still running when the tests of example.test/guards/cmd/hello ended\n", "panic: test timed out after 5s\n", "hello | check", "\nRED: hello\n")
	if strings.Contains(out, "did not end within") {
		t.Errorf("the step was ended, not the test:\n%s", out)
	}
}

// The names come from the events alone: no output here says which test was running, and the
// second package has no end, as when the step itself is ended.
func TestTheLogNamesTheTestsThatWereRunning(t *testing.T) {
	got := testLog(`{"Action":"start","Package":"a"}
{"Action":"run","Package":"a","Test":"TestQuiet"}
{"Action":"output","Package":"a","Test":"TestQuiet","Output":"warning: of a green test\n"}
{"Action":"pass","Package":"a","Test":"TestQuiet"}
{"Action":"output","Package":"a","Output":"PASS\n"}
{"Action":"output","Package":"a","Output":"ok  \ta\t0.1s\n"}
{"Action":"pass","Package":"a"}
{"Action":"run","Package":"b","Test":"TestEnded"}
{"Action":"output","Package":"b","Test":"TestEnded","Output":"=== RUN   TestEnded\n"}
{"Action":"output","Package":"b","Test":"TestEnded","Output":"--- PASS: TestEnded (0.00s)\n"}
{"Action":"pass","Package":"b","Test":"TestEnded"}
{"Action":"run","Package":"b","Test":"TestWaits"}
{"Action":"pause","Package":"b","Test":"TestWaits"}
{"Action":"run","Package":"b","Test":"TestParallel"}
{"Action":"pause","Package":"b","Test":"TestParallel"}
{"Action":"run","Package":"b","Test":"TestParent"}
{"Action":"run","Package":"b","Test":"TestParent/sub"}
{"Action":"cont","Package":"b","Test":"TestParallel"}
{"Action":"output","Package":"b","Test":"TestParallel","Output":"the end\n"}
no event
`)
	want := `no event
ok  	a	0.1s
run-all: TestParallel was still running when the tests of b ended
run-all: TestParent/sub was still running when the tests of b ended
the end
`
	if got != want {
		t.Errorf("the log is\n%s\nwant\n%s", got, want)
	}
}

// What a green guard says about a baseline, or as a warning, is shown; the rest is not.
func TestTheMarkedLinesOfAGreenGuardAreShown(t *testing.T) {
	root := tree(t, map[string]string{
		"tools/guards/manifests/s.json": script(`{"name": "check", "run": [
			"echo slack base.json: lines: a.go: at 1, baseline 2, room 1", "echo model: slack base.json: x",
			"echo ::warning title=t::text", "echo WARNING: late", "echo no slack here", "echo slacken", "echo fine"]}`),
	})
	code, out := start(t, root, "-only", "s")
	const lines = "s | check: slack base.json: lines: a.go: at 1, baseline 2, room 1\ns | check: model: slack base.json: x\n" +
		"s | check: ::warning title=t::text\ns | check: WARNING: late\n"
	want(t, code, 0, out, "\nLines of green guards:\n"+lines+"\n")
	if b, _ := os.ReadFile(os.Getenv("GITHUB_STEP_SUMMARY")); string(b) != "Lines of green guards:\n\n```\n"+lines+"```\n" {
		t.Errorf("GITHUB_STEP_SUMMARY holds %q", b)
	}
}

// The workflow holds the set-up and run-all. What a merge brings back into it is refused
// with its line and its place; a version, a hash and a comment may change.
func TestTheWorkflowHoldsNoGuard(t *testing.T) {
	const guards = "      - name: guards\n"
	const belongs = "belongs in tools/guards/manifests/<guard>.json"
	for name, c := range map[string]struct{ old, now, says string }{
		"a step of a guard":        {guards, "      - name: 'new | check'\n        run: |\n          bash scripts/check-new.sh\n" + guards, "is no part of the set-up: bash scripts/check-new.sh\n\ta step, an argument or a variable of a guard " + belongs},
		"a step after the verdict": {"= success\n", "= success\n      - run: bash scripts/check-new.sh\n", belongs},
		"a variable of the step":   {"          PR_BODY:", "          NEW_TOOLS: required\n          PR_BODY:", "is no part of the set-up: NEW_TOOLS: required"},
		"a variable of the job":    {"    steps:\n", "    env:\n      NEW_TOOLS: required\n    steps:\n", belongs},
		"a guard in the set-up":    {"pip install --quiet pyyaml", "pip install --quiet pyyaml && bash scripts/check-new.sh", belongs},
		"an argument of run-all":   {"./cmd/run-all\n", "./cmd/run-all -only hello\n", belongs},
		"a path filter":            {"  pull_request:\n", "  pull_request:\n    paths: [scripts/**]\n", "is no part of the set-up: paths:"},
		"a line that left":         {"        continue-on-error: true\n", "", "a line of the set-up is missing: continue-on-error: true"},
		"the last line that left":  {"          test \"$OUTCOME\" = success\n", "", "a line of the set-up is missing: test"},
	} {
		t.Run(name, func(t *testing.T) {
			if n := strings.Count(workflowText, c.old); n != 1 {
				t.Fatalf("workflow.txt holds %q %d times", c.old, n)
			}
			code, out := start(t, tree(t, map[string]string{workflow: strings.Replace(workflowText, c.old, c.now, 1)}))
			want(t, code, 2, out, workflow+": ", c.says)
		})
	}
	newer := strings.ReplaceAll(workflowText, "@<version>", "@"+strings.Repeat("ab", 20)+" # v9.1.0")
	newer = "# a comment\n" + strings.ReplaceAll(newer, " version: <version>", " version: v4.0.1")
	code, out := start(t, tree(t, map[string]string{workflow: newer}), "-list")
	want(t, code, 0, out, "hello: it greets")
}

// Steps of one named tree share a copy, in the order of after; the checkout keeps its files.
func TestAStepThatWritesWorksInACopy(t *testing.T) {
	root := tree(t, map[string]string{
		"file": "old\n",
		"tools/guards/manifests/w.json": script(`
			{"name": "reads it", "tree": "own", "after": ["w | writes"], "run": ["grep -q new file"]},
			{"name": "writes", "tree": "own", "run": ["sleep 1", "echo new > file"]},
			{"name": "reads the checkout after it", "after": ["w | writes"], "run": ["grep -q old file"]}`),
	})
	code, out := start(t, root, "-only", "w")
	want(t, code, 0, out, "3 steps in")
	b, _ := os.ReadFile(filepath.Join(root, "file")) // #nosec G304 -- a file of the test
	if string(b) != "old\n" {
		t.Errorf("the checkout was changed: %q", b)
	}
}

func TestTheSteps(t *testing.T) {
	root := tree(t, map[string]string{
		"tools/guards/manifests/s.json": script(`
			{"name": "a", "run": ["true"], "env": {"GREETING": "$HOME/x"}},
			{"name": "b", "run": ["test \"$GREETING\" = \"$HOME/x\""], "env": {"GREETING": "$HOME/x"}, "events": ["push"]},
			{"name": "c", "run": ["true"], "events": ["workflow_dispatch", "pull_request"]}`),
	})
	// The first line of each: the count, and with it every step that does not run is named.
	for event, lines := range map[string][]string{
		"pull_request":      {"LEFT OUT  s | b: it runs on push, not on pull_request\n4 steps: 3 run on pull_request, 1 left out\n", "s | a", "s | c"},
		"push":              {"LEFT OUT  s | c: it runs on workflow_dispatch, pull_request, not on push\n4 steps: 3 run on push, 1 left out\n", "s | b", "hello | check"},
		"workflow_dispatch": {"4 steps: 1 run on workflow_dispatch, 3 left out\n"},
	} {
		code, out := start(t, root, "-event", event)
		want(t, code, 0, out, lines...)
		if n := strings.Count(out, "\nok "); n != len(lines) {
			t.Errorf("%s ran %d steps, want %d:\n%s", event, n, len(lines), out)
		}
	}
	code, out := start(t, root, "-event", "release")
	want(t, code, 2, out, "no step runs on the event")
	code, out = start(t, root, "-only", "nobody")
	want(t, code, 2, out, `no guard "nobody"`)
}

func TestAManifestThatIsWrongStopsTheRound(t *testing.T) {
	ok := `{"name": "check", "run": ["true"]}`
	for name, c := range map[string]struct {
		file, text, says string
	}{
		"a command without one":     {"tools/guards/cmd/new/main.go", "package main\n\nfunc main() {}\n", "manifests/new.json: missing"},
		"an unknown field":          {"tools/guards/manifests/s.json", `{"holds": "x", "stepz": []}`, "unknown field"},
		"two documents":             {"tools/guards/manifests/s.json", script(ok) + "{}", "text after the manifest"},
		"no steps":                  {"tools/guards/manifests/s.json", `{"holds": "x"}`, "no steps"},
		"nothing held":              {"tools/guards/manifests/s.json", `{"steps": [` + ok + `]}`, "holds is empty"},
		"steps and elsewhere":       {"tools/guards/manifests/hello.json", `{"holds": "x", "elsewhere": "y", "steps": [` + ok + `]}`, "exclude each other"},
		"a script that is no guard": {"tools/guards/manifests/s.json", `{"elsewhere": "y"}`, "belong to a guard with a folder in cmd/"},
		"a test that is not there":  {"tools/guards/manifests/hello.json", `{"elsewhere": "y", "test": {}}`, "no _test.go file"},
		"tools that may be absent":  {"tools/guards/cmd/hello/main_test.go", "package main\n\nvar _ = os.Getenv(\"HELLO_TOOLS\") == \"required\"\n", "hello.json: its tests skip without their tools unless HELLO_TOOLS"},
		"a file of another kind":    {"tools/guards/manifests/s.yaml", "x", "not a .json file"},
		"a name with a space":       {"tools/guards/manifests/a b.json", script(ok), "is no name of a guard"},
		"a step twice":              {"tools/guards/manifests/s.json", script(ok + "," + ok), `two steps are named "s | check"`},
		"an empty run":              {"tools/guards/manifests/s.json", script(`{"name": "check", "run": [" "]}`), "needs a name of one line and a run"},
		"an unknown event":          {"tools/guards/manifests/s.json", script(`{"name": "check", "run": ["true"], "events": ["pull-request"]}`), "unknown event"},
		"a wait for nobody":         {"tools/guards/manifests/s.json", script(`{"name": "check", "run": ["true"], "after": ["x | y"]}`), "after names no step"},
		"a wait for itself":         {"tools/guards/manifests/s.json", script(`{"name": "a", "run": ["true"], "after": ["s | b"]}, {"name": "b", "run": ["true"], "after": ["s | a"]}`), "waits for itself"},
		"a wait past its event": {"tools/guards/manifests/s.json",
			script(`{"name": "a", "run": ["true"], "events": ["push"]}, {"name": "b", "run": ["true"], "after": ["s | a"]}`), "runs on pull_request"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := start(t, tree(t, map[string]string{c.file: c.text}))
			want(t, code, 2, out, c.says)
		})
	}
}

// The manifests of this repository are read without a fault, and tree-guards.yaml runs
// them: the last step of the job fails unless the step guards passed, runs after a
// failure too, and its name is the verdict.
func TestTheRepository(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	steps, holds, err := load(root, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"no-conflict-markers", "python-shrinks", "kit-policies", "secret-guards"} {
		if holds[g] == "" || !slices.ContainsFunc(steps, func(s *step) bool { return s.guard == g }) {
			t.Errorf("the guard %s runs no step", g)
		}
	}
	b, err := os.ReadFile("../../../../.github/workflows/tree-guards.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const end = `      - name: guards
        id: guards
        continue-on-error: true
        env:
          PR_BODY: ${{ github.event.pull_request.body }}
        run: cd tools/guards && go run ./cmd/run-all
      - name: ${{ steps.guards.outputs.verdict || 'the guards did not run to their end' }}
        if: ${{ !cancelled() }}
        env:
          OUTCOME: ${{ steps.guards.outcome }}
          VERDICT: ${{ steps.guards.outputs.verdict }}
        run: |
          echo "${VERDICT:-the guards did not run to their end}"
          test "$OUTCOME" = success
`
	if !strings.HasSuffix(string(b), end) {
		t.Errorf("tree-guards.yaml does not end in the step guards and its verdict:\n%s", end)
	}
	if n := len(regexp.MustCompile(`(?m)^ *continue-on-error:`).FindAll(b, -1)); n != 1 {
		t.Errorf("tree-guards.yaml has %d continue-on-error, want the one of the step guards", n)
	}
	if regexp.MustCompile(`(?m)^    if:|^ +paths(-ignore)?:`).Match(b) {
		t.Error("tree-guards.yaml has a job condition or a path filter")
	}
}
