package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestMain runs this test binary as ownci when OWNCI_TEST_AS_OWNCI=1: the runner's shell
// functions (dispatch.sh) and scripts (end-run.sh) call ownci, and the tests of a start by hand
// give them this package's own program. With OWNCI_TEST_TOKEN_FILE, status, gate and queue read
// the test's token file (the program's default is the machine's).
func TestMain(m *testing.M) {
	if os.Getenv("OWNCI_TEST_AS_OWNCI") == "1" {
		if tok := os.Getenv("OWNCI_TEST_TOKEN_FILE"); tok != "" && len(os.Args) > 1 {
			switch os.Args[1] {
			case "status", "gate", "queue":
				os.Args = append([]string{os.Args[0], os.Args[1], "-token-file", tok}, os.Args[2:]...)
			}
		}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// repoFile is the path of a file of the repository outside scripts/ci-runner that a test reads.
// deploy-runner.sh archives scripts/ci-runner and exactly the files of
// scripts/ci-runner/test-reads.txt, in the repository's layout, and runs the tests there: a test
// that reads a file the list does not name fails here as it would there, never skips.
func repoFile(t *testing.T, rel string) string {
	t.Helper()
	listed, err := readLines(filepath.Join("..", "test-reads.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(listed, rel) {
		t.Fatalf("%s is not in scripts/ci-runner/test-reads.txt: deploy-runner.sh would not archive it with the runner, and this test would fail there", rel)
	}
	p := filepath.Join("..", "..", "..", filepath.FromSlash(rel))
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("%s: %v (deploy-runner.sh archives the files of test-reads.txt with scripts/ci-runner, in the repository's layout)", rel, err)
	}
	return p
}

// A start by hand (dispatch.sh) on a pull request's head: every status it writes says so first,
// and keeps saying so when GitHub's 140 characters cut the description. Without the note the
// description is the watcher's own.
func TestAStatusOfAStartByHandSaysSo(t *testing.T) {
	t.Setenv("OWNCI_STATUS_NOTE", "started by hand")
	p := newPoster("o/r", "sha", "", true)
	if err := p.post("handover-hermetic", "success", "success in 41m2s; log /var/lib/ci/hand/1-x/handover-hermetic.1.log", ""); err != nil {
		t.Fatal(err)
	}
	if got, want := p.lastPosted("handover-hermetic"), "success: started by hand: success in 41m2s; log /var/lib/ci/hand/1-x/handover-hermetic.1.log"; got != want {
		t.Errorf("posted %q, want %q", got, want)
	}
	if err := p.post("long", "failure", strings.Repeat("x", 200), ""); err != nil {
		t.Fatal(err)
	}
	got := strings.TrimPrefix(p.lastPosted("long"), "failure: ")
	if !strings.HasPrefix(got, "started by hand: ") || len([]rune(got)) != 140 {
		t.Errorf("a long description of a start by hand: %q (%d characters)", got, len([]rune(got)))
	}
	if !isHand(got) {
		t.Errorf("isHand(%q) is false", got)
	}
	t.Setenv("OWNCI_STATUS_NOTE", "")
	q := newPoster("o/r", "sha", "", true)
	if err := q.post("c", "success", "success in 1s", ""); err != nil {
		t.Fatal(err)
	}
	if got := q.lastPosted("c"); got != "success: success in 1s" {
		t.Errorf("a run of the pull request's own event: %q", got)
	}
}

// handover-hermetic of conformance-local.yaml runs only on a start by hand or a merge group, and
// runs on the machine (host-jobs.txt): it binds a folder of its job into the fixture registry and
// writes a line of /etc/hosts. A workflow_dispatch of the workflow selects both of its jobs, each
// in host mode, so that a start of the job alone (OWNCI_DISPATCH_JOB) is queued as a host
// workflow. Read from the files of the repository: host-jobs.txt and the workflow itself.
func TestTheHandOverJobOfConformanceLocalRunsOnTheMachine(t *testing.T) {
	host, err := readHostJobs(filepath.Join("..", "host-jobs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yqJSON(repoFile(t, ".github/workflows/conformance-local.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { eventName = "pull_request" }()
	eventName = "workflow_dispatch"
	got, err := selectWorkflow("conformance-local.yaml", raw, nil, "fix/x", "synchronize", host)
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]string{}
	for _, s := range got {
		if s.Decision != "run" {
			t.Fatalf("a workflow_dispatch of conformance-local.yaml: %+v", s)
		}
		modes[s.JobID] = s.Mode
	}
	for _, id := range []string{"conformance-local", "handover-hermetic"} {
		if modes[id] != "host" {
			t.Errorf("the job %s runs in mode %q, not on the machine (host-jobs.txt): %+v", id, modes[id], got)
		}
	}
}

// checkoutWith makes a checkout of the repository that holds the real conformance-local.yaml,
// or the text given in its place.
func checkoutWith(t *testing.T, text string) string {
	t.Helper()
	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if text == "" {
		b, err := os.ReadFile(repoFile(t, ".github/workflows/conformance-local.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		text = string(b)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "conformance-local.yaml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The job handover-hermetic runs only on a start by hand (host-jobs.txt, third word hand), and
// names the paths it is for in its own step decide (paths='...' of conformance-local.yaml, the one
// place the list is written). A change that touches one of them requires a start by hand of it;
// one that touches none does not; when the paths cannot be read the change requires it (a change
// must not end the requirement by hiding the list).
func TestAJobOfAStartByHandIsRequiredWhenItsPathsChange(t *testing.T) {
	lines, err := readLines(filepath.Join("..", "host-jobs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(lines, "conformance-local.yaml handover-hermetic hand") {
		t.Fatalf("host-jobs.txt does not mark handover-hermetic of conformance-local.yaml as a job of a start by hand (third word hand)")
	}
	co := checkoutWith(t, "")
	want := "OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic sh /opt/ownci/src/run-pr.sh 9663"
	for _, c := range []struct {
		changed []string
		need    string
	}{
		{[]string{"README.md", "tests/hermetic/handover/handover.sh"}, "required"},
		{[]string{"core/cmd/sovereign-ops/main.go"}, "required"},
		{[]string{"scripts/local-pack.sh"}, "required"},
		{[]string{".github/workflows/conformance-local.yaml"}, "required"},
		{[]string{"README.md", "scripts/local-pack.sh.bak", "docs/x.md"}, "optional"},
		{nil, "optional"},
	} {
		h := handJob(co, "conformance-local.yaml", "handover-hermetic", c.changed, "9663")
		if h.Need != c.need || h.Context != "handover-hermetic" || h.Command != want {
			t.Errorf("changed %v: %+v, want %s, context handover-hermetic, command %q", c.changed, h, c.need, want)
		}
		if len(strings.Split(h.String(), "\t")) != 6 || strings.Contains(h.String(), "\t\t") {
			t.Errorf("the line of %v has an empty or a missing field: %q", c.changed, h.String())
		}
	}
	hidden := checkoutWith(t, "name: c\non: workflow_dispatch\njobs:\n  handover-hermetic:\n    runs-on: ubuntu-latest\n    steps:\n      - id: decide\n        run: echo all\n")
	if h := handJob(hidden, "conformance-local.yaml", "handover-hermetic", []string{"README.md"}, "1"); h.Need != "required" || !strings.Contains(h.Why, "could not be read") {
		t.Errorf("a step decide without its paths: %+v, want required", h)
	}
	gone := checkoutWith(t, "name: c\non: workflow_dispatch\njobs:\n  other:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n")
	if h := handJob(gone, "conformance-local.yaml", "handover-hermetic", []string{"tests/hermetic/handover/x"}, "1"); h.Need != "optional" {
		t.Errorf("a workflow without the job: %+v, want optional (nothing to start)", h)
	}
}

// ci-gate counts a context the change requires a start by hand of only by a status a start by
// hand wrote: missing, or written by the timer (its "needs a start by hand", or a skip that reads
// as a pass), it is not ended; a start by hand's result counts as any status, the worst winning.
func TestTheGateCountsARequiredJobOnlyByAStartByHand(t *testing.T) {
	req := map[string]bool{"handover-hermetic": true}
	green := commitStatus{Context: "lint", State: "success", Description: "success in 1m"}
	for _, c := range []struct {
		name string
		hand *commitStatus
		want string
	}{
		{"no status", nil, "pending"},
		{"the skip of a pull request run", &commitStatus{Context: "handover-hermetic", State: "success", Description: "skipped: the install is judged on main (ruling 275), not on a pull request"}, "pending"},
		{"needs a start by hand", &commitStatus{Context: "handover-hermetic", State: "pending", Description: "needs a start by hand (x)"}, "pending"},
		{"a start by hand that runs", &commitStatus{Context: "handover-hermetic", State: "pending", Description: "started by hand: running on ci-runner-2"}, "pending"},
		{"a red start by hand", &commitStatus{Context: "handover-hermetic", State: "failure", Description: "started by hand: failure in 41m"}, "failure"},
		{"a green start by hand", &commitStatus{Context: "handover-hermetic", State: "success", Description: "started by hand: success in 41m"}, "success"},
	} {
		all := []commitStatus{green}
		if c.hand != nil {
			all = append(all, *c.hand)
		}
		if got, desc := gateVerdictWithout("ci-gate", handRequired(all, req), nil); got != c.want {
			t.Errorf("%s: ci-gate %s (%s), want %s", c.name, got, desc, c.want)
		}
	}
	// Not required: a skip passes, as before; a start by hand's red still counts.
	if got, _ := gateVerdictWithout("ci-gate", handRequired([]commitStatus{green, {Context: "handover-hermetic", State: "success", Description: "skipped: x"}}, nil), nil); got != "success" {
		t.Errorf("a change that does not require it: ci-gate %s, want success", got)
	}
}

// fakeGitHub is a stand-in for GitHub's commit statuses: POST /repos/<repo>/statuses/<sha> and
// GET /repos/<repo>/commits/<sha>/status (the newest status of each context).
type fakeGitHub struct {
	mu    sync.Mutex
	posts map[string][]commitStatus
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && len(parts) == 5 && parts[3] == "statuses":
		var b commitStatus
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.posts[parts[4]] = append(f.posts[parts[4]], b)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && len(parts) == 6 && parts[3] == "commits" && parts[5] == "status":
		all := f.latestLocked(parts[4])
		if r.URL.Query().Get("page") != "1" {
			all = nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(f.latestLocked(parts[4])), "statuses": all})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) latestLocked(sha string) []commitStatus {
	last := map[string]commitStatus{}
	for _, s := range f.posts[sha] {
		last[s.Context] = s
	}
	var out []commitStatus
	for _, s := range last {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Context < out[j].Context })
	return out
}

// status is "state: description" of the newest status of a context, "" when there is none.
func (f *fakeGitHub) status(sha, context string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.latestLocked(sha) {
		if s.Context == context {
			return s.State + ": " + s.Description
		}
	}
	return ""
}

func (f *fakeGitHub) post(sha string, s commitStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts[sha] = append(f.posts[sha], s)
}

// handShell runs one step ($STEP) of the runner's shell functions (dispatch.sh, of $here), with
// this test binary as ownci ($OWNCI_TEST_BIN, TestMain) and the token file of the test.
const handShell = `. "$here/dispatch.sh"
ownci() {
  _oc="$1"
  shift
  case "$_oc" in status | gate | queue) set -- -token-file "$OWNCI_TEST_TOKEN" "$@" ;; esac
  OWNCI_TEST_AS_OWNCI=1 "$OWNCI_TEST_BIN" "$_oc" "$@"
}
eval "$STEP"
`

// checkoutWithChecks is checkoutWith(t, "") and a light workflow of every pull request,
// checks.yaml (its jobs lint and unit): the head's pull_request selection then names lint, unit
// and the two jobs of conformance-local.yaml (its install check and handover-hermetic), as the
// repository's own selection names light workflows beside the install.
func checkoutWithChecks(t *testing.T) string {
	t.Helper()
	co := checkoutWith(t, "")
	wf := "name: checks\non:\n  pull_request:\njobs:\n  lint:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n" +
		"  unit:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n"
	if err := os.WriteFile(filepath.Join(co, ".github", "workflows", "checks.yaml"), []byte(wf), 0o600); err != nil {
		t.Fatal(err)
	}
	return co
}

// gitIn runs git in dir as the runner's checkout is made, without the configuration of the
// machine running the test; it gives git's output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// handHarness runs the runner's own shell functions (dispatch.sh) with this package's ownci, the
// real host-jobs.txt and not-run.txt and a checkout of checkoutWithChecks, against a stand-in for
// GitHub's statuses. The checkout (co) is a git repository as run-pr.sh makes it for a start by
// hand: the head on its branch fix/x, its base's head as origin/main (the same commit, unless a
// test moves main on).
type handHarness struct {
	t     *testing.T
	gh    *fakeGitHub
	url   string
	token string
	self  string
	here  string
	co    string
	env   []string
}

func newHandHarness(t *testing.T) *handHarness {
	t.Helper()
	h := &handHarness{t: t, gh: &fakeGitHub{posts: map[string][]commitStatus{}}, co: checkoutWithChecks(t)}
	gitIn(t, h.co, "init", "-q", "-b", "fix/x")
	gitIn(t, h.co, "add", "-A")
	gitIn(t, h.co, "commit", "-q", "-m", "the head")
	gitIn(t, h.co, "update-ref", "refs/remotes/origin/main", "HEAD")
	srv := httptest.NewServer(h.gh)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	h.token = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(h.token, []byte("t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if h.self, err = os.Executable(); err != nil {
		t.Fatal(err)
	}
	if h.here, err = filepath.Abs(".."); err != nil {
		t.Fatal(err)
	}
	h.env = append(os.Environ(), "OWNCI_TEST_BIN="+h.self, "OWNCI_TEST_TOKEN="+h.token, "OWNCI_API_URL="+h.url,
		"here="+h.here, "REPO=o/r", "CO="+h.co, "KUBECONFIG=/dev/null", "OWNCI_STATUS_NOTE=",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	return h
}

// sh runs one step of the runner's shell functions; its variables come in the environment.
func (h *handHarness) sh(step string, vars ...string) {
	h.t.Helper()
	cmd := exec.Command("sh", "-c", handShell)
	cmd.Env = append(append(append([]string{}, h.env...), "STEP="+step), vars...)
	if out, err := cmd.CombinedOutput(); err != nil {
		h.t.Fatalf("%s: %v\n%s", step, err, out)
	}
}

// timer is the timer's run of a head (run-pr.sh): the jobs of a start by hand, then ci-gate. Its
// selection holds both jobs of conformance-local.yaml, as when the workflow is selected.
func (h *handHarness) timer(sha string, changed ...string) string {
	h.t.Helper()
	run := h.t.TempDir()
	if err := os.WriteFile(filepath.Join(run, "changed.txt"), []byte(strings.Join(changed, "\n")+"\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	sel := "run\tconformance-local.yaml\tconformance-local\thost\tconformance-local\t-\t-\tx\n" +
		"run\tconformance-local.yaml\thandover-hermetic\thost\thandover-hermetic\t-\t-\tx\n"
	if err := os.WriteFile(filepath.Join(run, "selection.tsv"), []byte(sel), 0o600); err != nil {
		h.t.Fatal(err)
	}
	h.sh(`hand_jobs "$CO" "$RUN/changed.txt" 9663 "$RUN/hand.tsv" && hand_timer "$RUN" "$SHA" && hand_gate "$SHA" conformance-local "$RUN/hand.tsv"`,
		"RUN="+run, "SHA="+sha)
	b, _ := fs.ReadFile(os.DirFS(run), "selection.tsv")
	if strings.Contains(string(b), "handover-hermetic") {
		h.t.Errorf("the timer's run kept handover-hermetic in its selection: its queue and watchers would write it\n%s", b)
	}
	return run
}

// handRunIn makes, in dir, the run folder of a start by hand on a pull request's head as
// run-pr.sh makes it for dispatch_run (src: the checkout; head.env; pr-changed.txt, the pull
// request's changed paths), and what ci-gate judges there (hand_scope: selection-pr.tsv, the
// head's pull_request selection by this package's ownci select, and hand.tsv).
func (h *handHarness) handRunIn(dir, sha string, changed ...string) string {
	h.t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		h.t.Fatal(err)
	}
	co := ""
	for _, e := range h.env {
		if strings.HasPrefix(e, "CO=") {
			co = strings.TrimPrefix(e, "CO=")
		}
	}
	if err := os.Symlink(co, filepath.Join(dir, "src")); err != nil {
		h.t.Fatal(err)
	}
	files := map[string]string{
		"head.env":       "REPO=o/r\nPR=9663\nHEAD_SHA=" + sha + "\nEVENT_REF=refs/heads/fix/x\nBASE_REF=main\n",
		"pr-changed.txt": strings.Join(changed, "\n") + "\n",
		"selection.tsv":  "run\tconformance-local.yaml\thandover-hermetic\thost\thandover-hermetic\t-\t-\tx\n",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
	h.sh(`hand_scope "$RUN" 9663`, "RUN="+dir)
	return dir
}

func (h *handHarness) handRun(sha string, changed ...string) string {
	h.t.Helper()
	return h.handRunIn(filepath.Join(h.t.TempDir(), "run"), sha, changed...)
}

// hand is a start by hand of handover-hermetic on the head (dispatch_run): its status, then
// ci-gate again, as its own run posts them (dispatch_gate).
func (h *handHarness) hand(sha, run, state, desc string) {
	h.t.Helper()
	h.sh(`dispatch_env "$HAND_NOTE" && ownci status -repo o/r -sha "$SHA" -context handover-hermetic -state "$STATE" -description "$DESC" && dispatch_gate "$RUN" "$SHA"`,
		"SHA="+sha, "STATE="+state, "DESC="+desc, "RUN="+run)
}

// green writes the statuses the timer's run writes of the other jobs of the head's selection:
// lint and unit green, the install check skipped (ruling 275).
func (h *handHarness) green(sha string) {
	for _, c := range []string{"lint", "unit"} {
		h.gh.post(sha, commitStatus{Context: c, State: "success", Description: "success in 1m"})
	}
	h.gh.post(sha, commitStatus{Context: "conformance-local", State: "success", Description: "skipped: the install is judged on main (ruling 275), not on a pull request"})
}

// The gate of a head whose change needs a start by hand (second review of pull request 9663,
// finding 2), through the runner's own shell functions (dispatch.sh: hand_jobs, hand_timer,
// hand_gate, hand_scope, dispatch_gate, dispatch_env), this package's ownci, the real
// host-jobs.txt and the real conformance-local.yaml, against a stand-in for GitHub's statuses:
//   - a head that touches tests/hermetic/handover/ with no start by hand: ci-gate is not green,
//     and the job's status names the command; a skip written over it does not make it green;
//   - a red start by hand makes ci-gate red although every status of the timer's run is green;
//     the timer's later run of the head does not write over it;
//   - a green one makes ci-gate green; the timer's later run does not write over it either;
//   - a head that touches none of its paths is not judged on it;
//   - a start by hand that writes its status BEFORE the timer's run of the head has written any
//     (third review, finding 1): ci-gate stays pending until that run has reported, then green.
func TestTheGateOfAHeadThatNeedsAStartByHand(t *testing.T) {
	h := newHandHarness(t)
	gh := h.gh
	cmd := "OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic sh /opt/ownci/src/run-pr.sh 9663"

	// 1. The head touches tests/hermetic/handover/ and nobody started the job by hand.
	red := "aaaa"
	h.green(red)
	run := h.timer(red, "tests/hermetic/handover/handover.sh", "README.md")
	if got, want := gh.status(red, "handover-hermetic"), "pending: needs a start by hand ("+cmd+")"; got != want {
		t.Errorf("1. the job's status: %q, want %q", got, want)
	}
	if got := gh.status(red, "ci-gate"); !strings.HasPrefix(got, "pending: ") {
		t.Errorf("1. ci-gate with no start by hand: %q, want pending", got)
	}
	gh.post(red, commitStatus{Context: "handover-hermetic", State: "success", Description: "skipped: the install is judged on main (ruling 275), not on a pull request"})
	h.sh(`hand_gate "$SHA" conformance-local "$RUN/hand.tsv"`, "SHA="+red, "RUN="+run)
	if got := gh.status(red, "ci-gate"); !strings.HasPrefix(got, "pending: ") {
		t.Errorf("1. ci-gate over a skip of the required job: %q, want pending", got)
	}

	// 2. A red start by hand: ci-gate red although the timer's run was green; the timer's later
	// run does not write over it.
	hrun := h.handRun(red, "tests/hermetic/handover/handover.sh", "README.md")
	h.hand(red, hrun, "pending", "queued on ci-runner-2")
	if got := gh.status(red, "ci-gate"); !strings.HasPrefix(got, "pending: ") {
		t.Errorf("2. ci-gate while the start by hand runs: %q, want pending", got)
	}
	h.hand(red, hrun, "failure", "failure in 41m2s")
	if got := gh.status(red, "ci-gate"); !strings.HasPrefix(got, "failure: ") {
		t.Errorf("2. ci-gate after a red start by hand: %q, want failure", got)
	}
	h.timer(red, "tests/hermetic/handover/handover.sh", "README.md")
	if got, want := gh.status(red, "handover-hermetic"), "failure: started by hand: failure in 41m2s"; got != want {
		t.Errorf("2. the timer's later run wrote over the start by hand: %q, want %q", got, want)
	}
	if got := gh.status(red, "ci-gate"); !strings.HasPrefix(got, "failure: ") {
		t.Errorf("2. ci-gate after the timer's later run: %q, want failure", got)
	}

	// 3. A green start by hand: ci-gate green; the timer's later run does not write over it.
	ok := "bbbb"
	h.green(ok)
	h.timer(ok, "tests/hermetic/handover/handover.sh")
	h.hand(ok, h.handRun(ok, "tests/hermetic/handover/handover.sh"), "success", "success in 40m")
	if got := gh.status(ok, "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("3. ci-gate after a green start by hand: %q, want success", got)
	}
	h.timer(ok, "tests/hermetic/handover/handover.sh")
	if got, want := gh.status(ok, "handover-hermetic"), "success: started by hand: success in 40m"; got != want {
		t.Errorf("3. the timer's later run wrote over the start by hand: %q, want %q", got, want)
	}
	if got := gh.status(ok, "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("3. ci-gate after the timer's later run: %q, want success", got)
	}

	// 4. A head that touches none of its paths is not judged on it: skipped, ci-gate green.
	none := "cccc"
	h.green(none)
	h.timer(none, "README.md")
	if got := gh.status(none, "handover-hermetic"); !strings.HasPrefix(got, "success: skipped: runs only on a start by hand") {
		t.Errorf("4. the job's status on a head that touches none of its paths: %q", got)
	}
	if got := gh.status(none, "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("4. ci-gate on a head that touches none of its paths: %q, want success", got)
	}

	// 5. The start by hand writes its status first, before the timer's run of the head has written
	// any: ci-gate pending, its own run has not reported; then that run reports green, and its
	// ci-gate is green with the start by hand's result, which it does not write over.
	first := "eeee"
	frun := h.handRun(first, "tests/hermetic/handover/handover.sh")
	h.hand(first, frun, "success", "success in 39m")
	if got := gh.status(first, "ci-gate"); !strings.HasPrefix(got, "pending: "+notReported) {
		t.Errorf("5. ci-gate of a green start by hand before the head's own run: %q, want pending, %q", got, notReported)
	}
	h.green(first)
	h.timer(first, "tests/hermetic/handover/handover.sh")
	if got, want := gh.status(first, "handover-hermetic"), "success: started by hand: success in 39m"; got != want {
		t.Errorf("5. the timer's run wrote over the start by hand: %q, want %q", got, want)
	}
	if got := gh.status(first, "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("5. ci-gate once the head's own run has reported: %q, want success", got)
	}
	h.sh(`dispatch_gate "$RUN" "$SHA"`, "RUN="+frun, "SHA="+first)
	if got := gh.status(first, "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("5. ci-gate of the start by hand again, once the head's own run has reported: %q, want success", got)
	}
}

// A start by hand never makes ci-gate green alone (third review of pull request 9663, finding 1):
// the ci-gate it posts (dispatch_gate, through the runner's own shell functions and this
// package's ownci) counts every context of the head's pull_request selection (hand_scope:
// selection-pr.tsv of ownci select: lint, unit, conformance-local, handover-hermetic), and one
// with no status is not ended. On a head the poller never runs (a branch outside its prefixes, a
// draft label), or one whose timer's run has not started, the pull request's own run has written
// nothing: ci-gate stays pending, "the pull request's own run has not reported yet".
func TestAStartByHandAloneNeverMakesTheGateGreen(t *testing.T) {
	h := newHandHarness(t)
	gh := h.gh
	gate := func(sha string) string { return gh.status(sha, "ci-gate") }

	// 1. No status of the head's own run; one green start by hand.
	alone := "ffff"
	run := h.handRun(alone, "tests/hermetic/handover/handover.sh")
	for _, c := range []string{"lint", "unit", "conformance-local", "handover-hermetic"} {
		b, _ := fs.ReadFile(os.DirFS(run), "selection-pr.tsv")
		if !strings.Contains(string(b), "\t"+c+"\t") {
			t.Fatalf("the head's pull_request selection does not name %s:\n%s", c, b)
		}
	}
	h.hand(alone, run, "success", "success in 40m")
	if got := gate(alone); !strings.HasPrefix(got, "pending: "+notReported) || !strings.Contains(got, "lint (no status)") {
		t.Errorf("1. one green start by hand, nothing of the head's own run: ci-gate %q, want pending, %q, naming lint", got, notReported)
	}
	// A red one: red, the worst winning.
	redAlone := "f0f0"
	h.hand(redAlone, h.handRun(redAlone, "tests/hermetic/handover/handover.sh"), "failure", "failure in 40m")
	if got := gate(redAlone); !strings.HasPrefix(got, "failure: ") {
		t.Errorf("1. one red start by hand: ci-gate %q, want failure", got)
	}

	// 2. Every context of the selection has a green status (the head's own run reported): green.
	h.green(alone)
	h.sh(`dispatch_gate "$RUN" "$SHA"`, "RUN="+run, "SHA="+alone)
	if got := gate(alone); !strings.HasPrefix(got, "success: ") {
		t.Errorf("2. every selected context green and the start by hand green: ci-gate %q, want success", got)
	}

	// 3. One selected context has no status: pending, naming it. Also the install check, which
	// ci-gate does not judge: its own run writes it, so a missing one is not ended either.
	for _, c := range []struct{ sha, missing string }{{"gggg", "unit"}, {"g0g0", "conformance-local"}} {
		for _, s := range []commitStatus{
			{Context: "lint", State: "success", Description: "success in 1m"},
			{Context: "unit", State: "success", Description: "success in 1m"},
			{Context: "conformance-local", State: "success", Description: "skipped: the install is judged on main (ruling 275), not on a pull request"},
		} {
			if s.Context != c.missing {
				gh.post(c.sha, s)
			}
		}
		h.hand(c.sha, h.handRun(c.sha, "tests/hermetic/handover/handover.sh"), "success", "success in 40m")
		if got := gate(c.sha); !strings.HasPrefix(got, "pending: "+notReported) || !strings.Contains(got, c.missing+" (no status)") {
			t.Errorf("3. %s has no status: ci-gate %q, want pending, naming %s (no status)", c.missing, got, c.missing)
		}
	}

	// 4. The head's selection could not be made (no selection-pr.tsv): pending, never success,
	// although every status of the head is green.
	if err := os.Remove(filepath.Join(run, "selection-pr.tsv")); err != nil {
		t.Fatal(err)
	}
	h.sh(`dispatch_gate "$RUN" "$SHA"`, "RUN="+run, "SHA="+alone)
	if got := gate(alone); !strings.HasPrefix(got, "pending: "+notReported) {
		t.Errorf("4. no selection of the head: ci-gate %q, want pending, %q", got, notReported)
	}

	// 5. A head that touches none of the job's paths, started by hand all the same: its own run
	// has not reported, so ci-gate is not green either.
	optional := "hhhh"
	h.hand(optional, h.handRun(optional, "README.md"), "success", "success in 40m")
	if got := gate(optional); !strings.HasPrefix(got, "pending: "+notReported) {
		t.Errorf("5. a start by hand the change does not require, nothing of the head's own run: ci-gate %q, want pending", got)
	}
}

// handGateVerdict, the rule itself: with the head's pull_request selection every context of its
// run lines counts, the install check too; required jobs of a start by hand count only by such a
// start's status; a selection that cannot be read, or names no job, is never success.
func TestTheGateOfAStartByHandCountsThePullRequestsSelection(t *testing.T) {
	dir := t.TempDir()
	sel := filepath.Join(dir, "selection-pr.tsv")
	lines := "run\tw.yaml\tlint\tlight\tlint\t-\t-\tx\n" +
		"run\tconformance-local.yaml\tconformance-local\thost\tconformance-local\t-\t-\tx\n" +
		"run\tconformance-local.yaml\thandover-hermetic\thost\thandover-hermetic\t-\t-\tx\n" +
		"skip\tother.yaml\t-\tnone\t-\t-\t-\tpaths\n"
	if err := os.WriteFile(sel, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.tsv")
	if err := os.WriteFile(empty, []byte("skip\tother.yaml\t-\tnone\t-\t-\t-\tpaths\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ex := map[string]bool{"conformance-local": true}
	req := map[string]bool{"handover-hermetic": true}
	handGreen := commitStatus{Context: "handover-hermetic", State: "success", Description: "started by hand: success in 40m"}
	lint := commitStatus{Context: "lint", State: "success", Description: "success in 1m"}
	skip := commitStatus{Context: "conformance-local", State: "success", Description: "skipped: the install is judged on main"}
	for _, c := range []struct {
		name   string
		all    []commitStatus
		req    map[string]bool
		file   string
		want   string
		prefix string
	}{
		{"one green start by hand alone", []commitStatus{handGreen}, req, sel, "pending", notReported},
		{"one green start by hand alone, not required", []commitStatus{handGreen}, nil, sel, "pending", notReported},
		{"the install check missing", []commitStatus{handGreen, lint}, req, sel, "pending", notReported},
		{"lint missing", []commitStatus{handGreen, skip}, req, sel, "pending", notReported},
		{"every context", []commitStatus{handGreen, lint, skip}, req, sel, "success", "all 2 other statuses"},
		{"every context, the job only the timer's skip", []commitStatus{lint, skip, {Context: "handover-hermetic", State: "success", Description: "skipped: x"}}, req, sel, "pending", ""},
		{"a red start by hand alone", []commitStatus{{Context: "handover-hermetic", State: "failure", Description: "started by hand: failure"}}, req, sel, "failure", ""},
		{"no selection", []commitStatus{handGreen, lint, skip}, req, filepath.Join(dir, "missing.tsv"), "pending", notReported + " (its selection: "},
		{"a selection of no job", []commitStatus{handGreen, lint, skip}, req, empty, "pending", notReported + " (its selection: it names no job"},
		{"the timer's ci-gate (no selection given), as before", []commitStatus{handGreen}, req, "", "success", "all 1 other"},
	} {
		got, desc := handGateVerdict("ci-gate", c.all, ex, c.req, c.file)
		if got != c.want || !strings.HasPrefix(desc, c.prefix) {
			t.Errorf("%s: %s: %s, want %s: %s...", c.name, got, desc, c.want, c.prefix)
		}
	}
}

// A matrix job of the head's pull_request selection counts by the statuses its run writes
// (fourth review of pull request 9663, finding 1): the name of a combination (contextName: the
// matrix expressions filled in, or the name and the values in brackets), or its name as written
// when it never ran; a status whose name only begins like it does not count. The case of the
// review: a change of conformance-local.yaml, a path of handover-hermetic, also selects a
// workflow of every workflow change whose job is a matrix (test-ungated-trees.yaml, go-modules):
// once the timer's run has reported and the start by hand is green, ci-gate is green.
func TestTheGateOfAStartByHandCountsAMatrixJobByItsCombinations(t *testing.T) {
	h := newHandHarness(t)
	wf := "name: matrix\non:\n  pull_request:\n    paths:\n      - '.github/workflows/**'\njobs:\n" +
		"  go-modules:\n    name: go test — ${{ matrix.module }}\n    strategy:\n      matrix:\n        module: [core/a, core/b]\n" +
		"    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n" +
		"  build:\n    strategy:\n      matrix:\n        os: [linux]\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n"
	if err := os.WriteFile(filepath.Join(h.co, ".github", "workflows", "matrix.yaml"), []byte(wf), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, h.co, "add", "-A")
	gitIn(t, h.co, "commit", "-q", "-m", "a workflow of matrix jobs")
	gitIn(t, h.co, "update-ref", "refs/remotes/origin/main", "HEAD")
	changed := ".github/workflows/conformance-local.yaml"
	for _, c := range []struct {
		name, sha string
		ctxs      []string
		want      string
		names     []string
	}{
		{"every combination green", "m1m1", []string{"go test — core/a", "go test — core/b", "build (linux)"}, "success: ", nil},
		{"no status of the matrix jobs", "m2m2", nil, "pending: " + notReported, []string{"go test — ${{ matrix.module }} (no status)", "build (no status)"}},
		{"the matrix jobs never ran (their names as written)", "m3m3", []string{"go test — ${{ matrix.module }}", "build"}, "success: ", nil},
		{"names that only begin like theirs", "m4m4", []string{"go test", "builder (linux)", "build (linux"}, "pending: " + notReported, []string{"go test — ${{ matrix.module }} (no status)", "build (no status)"}},
	} {
		run := h.handRun(c.sha, changed)
		if c.sha == "m1m1" {
			b, _ := fs.ReadFile(os.DirFS(run), "selection-pr.tsv")
			for _, l := range []string{"run\tmatrix.yaml\tgo-modules\tlight\tgo test — ${{ matrix.module }}\tmodule\t", "run\tmatrix.yaml\tbuild\tlight\tbuild\tos\t", "\thandover-hermetic\t"} {
				if !strings.Contains(string(b), l) {
					t.Fatalf("the head's pull_request selection has no line %q:\n%s", l, b)
				}
			}
		}
		h.green(c.sha)
		for _, ctx := range c.ctxs {
			h.gh.post(c.sha, commitStatus{Context: ctx, State: "success", Description: "success in 1m"})
		}
		h.hand(c.sha, run, "success", "success in 40m")
		got := h.gh.status(c.sha, "ci-gate")
		if !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: ci-gate %q, want %q...", c.name, got, c.want)
		}
		for _, n := range c.names {
			if !strings.Contains(got, n) {
				t.Errorf("%s: ci-gate %q does not name %q", c.name, got, n)
			}
		}
	}
}

// combinationOf, the rule itself: the matrix expressions of a name stand for any text, the rest
// of the name for itself; a name without one stands for the name and the values in brackets.
func TestTheNameOfACombinationOfAMatrixJob(t *testing.T) {
	for _, c := range []struct {
		name, ctx string
		want      bool
	}{
		{"go test — ${{ matrix.module }}", "go test — core/services/auth", true},
		{"go test — ${{matrix.module}} on ${{ matrix.os }}", "go test — a on linux", true},
		{"chart/tests/*.sh — ${{ matrix.path }}", "chart/tests/*.sh — platform/x", true},
		{"chart/tests/*.sh — ${{ matrix.path }}", "chart/tests/a.sh — platform/x", false},
		{"x.y ${{ matrix.a }}", "xzy 1", false},
		{"go test — ${{ matrix.module }}", "go test", false},
		{"go test — ${{ matrix.module }}", "lint", false},
		{"build", "build (linux, 1.26)", true},
		{"build", "builder (linux)", false},
		{"build", "build (linux", false},
		{"build", "build", false},
	} {
		if got := combinationOf(c.name, c.ctx); got != c.want {
			t.Errorf("combinationOf(%q, %q) = %v, want %v", c.name, c.ctx, got, c.want)
		}
	}
}

// The selection a start by hand's ci-gate counts is the one the timer's run of the head makes, on
// the head merged into its base's head (fourth review of pull request 9663, finding 2): on a head
// behind main, a job main renamed counts by its new name, which the timer's run writes, never by
// the old one of the head's own tree. The merge's tree is removed again and the head's checkout
// stays as it was. A head that does not merge has no selection (the timer's run then writes no
// status): ci-gate stays pending.
func TestTheSelectionOfAStartByHandIsOfTheHeadMergedIntoItsBase(t *testing.T) {
	h := newHandHarness(t)
	checks := filepath.Join(h.co, ".github", "workflows", "checks.yaml")
	old, err := os.ReadFile(checks)
	if err != nil {
		t.Fatal(err)
	}
	rename := func(to string) {
		t.Helper()
		if err := os.WriteFile(checks, []byte(strings.Replace(string(old), "  unit:\n", "  "+to+":\n", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, h.co, "commit", "-q", "-a", "-m", "unit is "+to)
	}
	// main moves on: it renames the job unit.
	gitIn(t, h.co, "checkout", "-q", "--detach")
	rename("unit-renamed")
	gitIn(t, h.co, "update-ref", "refs/remotes/origin/main", "HEAD")
	gitIn(t, h.co, "checkout", "-q", "fix/x")
	head := gitIn(t, h.co, "rev-parse", "HEAD")
	clean := func(what, run string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(run, "pr-merge")); !os.IsNotExist(err) {
			t.Errorf("%s: the merge's tree stays (%v)", what, err)
		}
		if got := gitIn(t, h.co, "worktree", "list", "--porcelain"); strings.Count(got, "worktree ") != 1 {
			t.Errorf("%s: the checkout keeps another worktree:\n%s", what, got)
		}
		if got := gitIn(t, h.co, "symbolic-ref", "--short", "HEAD") + " " + gitIn(t, h.co, "rev-parse", "HEAD"); got != "fix/x "+head {
			t.Errorf("%s: the head's checkout is at %s, want fix/x %s", what, got, head)
		}
	}
	status := func(sha string, ctxs ...string) {
		for _, c := range ctxs {
			h.gh.post(sha, commitStatus{Context: c, State: "success", Description: "success in 1m"})
		}
		h.gh.post(sha, commitStatus{Context: "conformance-local", State: "success", Description: "skipped: the install is judged on main (ruling 275), not on a pull request"})
	}

	run := h.handRun("r1r1", "tests/hermetic/handover/handover.sh")
	b, err := os.ReadFile(filepath.Join(run, "selection-pr.tsv"))
	if err != nil {
		t.Fatalf("no selection of the head merged into main: %v", err)
	}
	if !strings.Contains(string(b), "\tunit-renamed\t") || strings.Contains(string(b), "\tunit\t") {
		t.Errorf("the selection is not of the head merged into main (unit-renamed, never unit):\n%s", b)
	}
	clean("a head behind main", run)
	status("r1r1", "lint", "unit-renamed")
	h.hand("r1r1", run, "success", "success in 40m")
	if got := h.gh.status("r1r1", "ci-gate"); !strings.HasPrefix(got, "success: ") {
		t.Errorf("a head behind main whose own run reported (unit-renamed): ci-gate %q, want success", got)
	}

	// The head renames the same job otherwise: it does not merge into main.
	rename("unit-head")
	head = gitIn(t, h.co, "rev-parse", "HEAD")
	run = h.handRun("r2r2", "tests/hermetic/handover/handover.sh")
	if _, err := os.Stat(filepath.Join(run, "selection-pr.tsv")); !os.IsNotExist(err) {
		t.Errorf("a head that does not merge has a selection (%v)", err)
	}
	clean("a head that does not merge", run)
	status("r2r2", "lint", "unit-head", "unit-renamed")
	h.hand("r2r2", run, "success", "success in 40m")
	if got := h.gh.status("r2r2", "ci-gate"); !strings.HasPrefix(got, "pending: "+notReported) {
		t.Errorf("a head that does not merge: ci-gate %q, want pending, %q", got, notReported)
	}
}

// end-run.sh ends a start by hand's own run (third review of pull request 9663, finding 4): the
// statuses of its selection that still read "started by hand: ..." (pending) end as error "ended
// by hand: <description>", so that a killed start does not read as running for ever; ci-gate is
// posted with the hand rule and the head's selection (dispatch_gate): the job the change requires
// needs a start by hand again, and the timer's next run writes its command again. The timer's
// statuses of the head stay. Ending the timer's run ends its own pending statuses, keeps the
// "needs a start by hand" one, and posts ci-gate with its hand.tsv. The run is a real process
// (sleep) whose folder is named by its pid, as run-pr.sh names it.
func TestEndingARunEndsOnlyItsOwnStatuses(t *testing.T) {
	h := newHandHarness(t)
	gh := h.gh
	state := t.TempDir()
	// ownci in PATH is this test binary (TestMain), with the test's token file.
	bin := t.TempDir()
	if err := os.Symlink(h.self, filepath.Join(bin, "ownci")); err != nil {
		t.Fatal(err)
	}
	header := filepath.Join(t.TempDir(), "auth.header")
	if err := os.WriteFile(header, []byte("Authorization: Bearer t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmdText := "OWNCI_DISPATCH=conformance-local.yaml OWNCI_DISPATCH_JOB=handover-hermetic sh /opt/ownci/src/run-pr.sh 9663"
	// endRun starts a run (a sleep) whose folder <work>/run-<time>-<pid> is made by mk, and ends it.
	endRun := func(sha string, mk func(pid int)) string {
		t.Helper()
		run := exec.Command("sleep", "600")
		if err := run.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- run.Wait() }()
		mk(run.Process.Pid)
		end := exec.Command("sh", "-c", `exec sh "$here/end-run.sh" "$PID" "$SHA" "timed out on the runner"`)
		end.Env = append(append([]string{}, h.env...), "PID="+strconv.Itoa(run.Process.Pid), "SHA="+sha, "OWNCI_STATE="+state, "OWNCI_REPO=o/r", "OWNCI_AUTH_HEADER="+header,
			"OWNCI_TEST_AS_OWNCI=1", "OWNCI_TEST_TOKEN_FILE="+h.token, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := end.CombinedOutput()
		if err != nil {
			t.Fatalf("end-run.sh: %v\n%s", err, out)
		}
		<-done
		return string(out)
	}

	// 1. A start by hand's own run, while the timer's run of the head runs too (unit pending).
	sha := "abab"
	h.green(sha)
	gh.post(sha, commitStatus{Context: "unit", State: "pending", Description: "running on ci-runner-1"})
	h.timer(sha, "tests/hermetic/handover/handover.sh")
	gh.post(sha, commitStatus{Context: "handover-hermetic", State: "pending", Description: "started by hand: running on ci-runner-2"})
	out := endRun(sha, func(pid int) {
		h.handRunIn(filepath.Join(state, "hand", "9663-"+sha, "run-20261205T000000Z-"+strconv.Itoa(pid)), sha, "tests/hermetic/handover/handover.sh")
	})
	if got, want := gh.status(sha, "handover-hermetic"), "error: ended by hand: timed out on the runner"; got != want {
		t.Errorf("1. the start by hand's status: %q, want %q\n%s", got, want, out)
	}
	if got := gh.status(sha, "unit"); got != "pending: running on ci-runner-1" {
		t.Errorf("1. the timer's status of unit: %q, want it as it was (the timer's run is not the one ended)", got)
	}
	if got := gh.status(sha, "ci-gate"); !strings.HasPrefix(got, "pending: ") || !strings.Contains(got, "handover-hermetic (needs a start by hand)") {
		t.Errorf("1. ci-gate after the start by hand was ended: %q, want pending, the job needing a start by hand again\n%s", got, out)
	}
	h.timer(sha, "tests/hermetic/handover/handover.sh")
	if got, want := gh.status(sha, "handover-hermetic"), "pending: needs a start by hand ("+cmdText+")"; got != want {
		t.Errorf("1. the timer's next run: %q, want %q (the command again)", got, want)
	}

	// 2. The timer's own run: its pending statuses end; the "needs a start by hand" one stays.
	tsha := "cdcd"
	h.green(tsha)
	gh.post(tsha, commitStatus{Context: "unit", State: "pending", Description: "running on ci-runner-1"})
	trun := h.timer(tsha, "tests/hermetic/handover/handover.sh")
	out = endRun(tsha, func(pid int) {
		dir := filepath.Join(state, "9663", tsha, "run-20261205T000000Z-"+strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"hand.tsv", "selection.tsv"} {
			b, err := fs.ReadFile(os.DirFS(trun), n)
			if err != nil {
				t.Fatal(err)
			}
			if n == "selection.tsv" {
				n = "selection-all.tsv"
			}
			if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	if got := gh.status(tsha, "unit"); got != "error: timed out on the runner" {
		t.Errorf("2. the timer's status of unit: %q, want error: timed out on the runner\n%s", got, out)
	}
	if got, want := gh.status(tsha, "handover-hermetic"), "pending: needs a start by hand ("+cmdText+")"; got != want {
		t.Errorf("2. the job of a start by hand: %q, want %q", got, want)
	}
	if got := gh.status(tsha, "ci-gate"); !strings.HasPrefix(got, "failure: ") {
		t.Errorf("2. ci-gate after the timer's run was ended: %q, want failure\n%s", got, out)
	}

	// 3. A start by hand of matrix jobs (fourth review, the nit on end-run.sh): the status of each
	// combination ends too (contextName: the expressions filled in, or the name and the values in
	// brackets); another start's status of a job whose name only begins like one of them, or
	// differs where the name has a character of a shell pattern (*), stays.
	msha := "efef"
	mine := []string{"go test — core/a", "go test — core/b", "build (linux)", "chart/tests/*.sh — platform/x"}
	others := []string{"builder (linux)", "chart/tests/a.sh — platform/x"}
	for _, c := range append(append([]string{}, mine...), others...) {
		gh.post(msha, commitStatus{Context: c, State: "pending", Description: "started by hand: running on ci-runner-2"})
	}
	out = endRun(msha, func(pid int) {
		dir := filepath.Join(state, "hand", "9663-"+msha, "run-20261205T000000Z-"+strconv.Itoa(pid))
		h.handRunIn(dir, msha, "tests/hermetic/handover/handover.sh")
		sel := "run\tm.yaml\tgo-modules\tlight\tgo test — ${{ matrix.module }}\tmodule\t-\tx\n" +
			"run\tm.yaml\tbuild\tlight\tbuild\tos\t-\tx\n" +
			"run\tm.yaml\tchart-tests\tlight\tchart/tests/*.sh — ${{ matrix.path }}\t-\t-\tx\n"
		if err := os.WriteFile(filepath.Join(dir, "selection.tsv"), []byte(sel), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	for _, c := range mine {
		if got, want := gh.status(msha, c), "error: ended by hand: timed out on the runner"; got != want {
			t.Errorf("3. the start by hand's status of the combination %s: %q, want %q\n%s", c, got, want, out)
		}
	}
	for _, c := range others {
		if got, want := gh.status(msha, c), "pending: started by hand: running on ci-runner-2"; got != want {
			t.Errorf("3. another start's status %s: %q, want it as it was %q", c, got, want)
		}
	}
}

// The runner's tests run on every pull request that changes what they read (third review of
// pull request 9663, finding 2): ownci's Go tests read the runner's scripts and lists
// (../dispatch.sh, ../end-run.sh, ../host-jobs.txt, ../test-reads.txt) and the files of
// test-reads.txt, and the deploy runs them; the runner's shell tests (test-*.sh) run nowhere else.
// test-ungated-trees.yaml starts both: its pull_request and push paths match every one of those
// files, and a step in the runner's folder runs every test-*.sh of it: its loop `for t in <tests>;
// do` runs each with `if sh "./$t"; then` (fourth review, the nit on this test: a name written
// anywhere in a step, an echo of it, ran nothing).
func TestTheRunnersTestsRunWhenTheirInputsChange(t *testing.T) {
	raw, err := yqJSON(repoFile(t, ".github/workflows/test-ungated-trees.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		On struct {
			PullRequest struct {
				Paths []string `json:"paths"`
			} `json:"pull_request"`
			Push struct {
				Paths []string `json:"paths"`
			} `json:"push"`
		} `json:"on"`
		Jobs map[string]struct {
			Steps []struct {
				Run string `json:"run"`
				Dir string `json:"working-directory"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	reads, err := readLines(filepath.Join("..", "test-reads.txt"))
	if err != nil {
		t.Fatal(err)
	}
	inputs := append([]string{}, reads...)
	for _, pat := range []string{"../*.sh", "../*.txt", "../*.env", "*.go"} {
		files, err := filepath.Glob(pat)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			inputs = append(inputs, filepath.ToSlash(filepath.Join("scripts/ci-runner/ownci", f)))
		}
	}
	match := func(paths []string, file string) bool {
		for _, p := range paths {
			if p == file || (strings.HasSuffix(p, "/**") && strings.HasPrefix(file, strings.TrimSuffix(p, "**"))) {
				return true
			}
		}
		return false
	}
	for _, f := range inputs {
		if !match(wf.On.PullRequest.Paths, f) {
			t.Errorf("a pull request that changes only %s does not start test-ungated-trees.yaml (on.pull_request.paths)", f)
		}
		if !match(wf.On.Push.Paths, f) {
			t.Errorf("a push to main that changes only %s does not start test-ungated-trees.yaml (on.push.paths)", f)
		}
	}
	tests, err := filepath.Glob("../test-*.sh")
	if err != nil || len(tests) == 0 {
		t.Fatalf("no shell test of the runner: %v", err)
	}
	loop := regexp.MustCompile(`(?m)^\s*for t in ([^;\n]+); do\s*$`)
	ran := map[string]bool{}
	for _, j := range wf.Jobs {
		for _, s := range j.Steps {
			m := loop.FindStringSubmatch(s.Run)
			if m == nil || s.Dir != "scripts/ci-runner" || !strings.Contains(s.Run, `if sh "./$t"; then`) {
				continue
			}
			for _, n := range strings.Fields(m[1]) {
				ran[n] = true
			}
		}
	}
	for _, f := range tests {
		if !ran[filepath.Base(f)] {
			t.Errorf("no step of test-ungated-trees.yaml runs the runner's shell test %s (in scripts/ci-runner, a loop `for t in ...; do` with `if sh \"./$t\"; then`)", filepath.Base(f))
		}
	}
}
