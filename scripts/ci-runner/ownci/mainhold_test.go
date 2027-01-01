package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestHoldAsCommand is no test of its own: it is the ownci of the scripts the tests below run.
func TestHoldAsCommand(t *testing.T) {
	if os.Getenv("OWNCI_TEST_COMMAND") != "1" {
		t.Skip("only as the command of the other tests")
	}
	for i, a := range os.Args {
		if a == "--" {
			os.Args = append([]string{"ownci"}, os.Args[i+1:]...)
			break
		}
	}
	main()
	os.Exit(0) // before the test's own "PASS" is printed
}

// cutLab is run-push.sh as it is over a scratch repository; the workflows are only noted.
type cutLab struct {
	t                  *testing.T
	dir, src, ci, here string
	bin                string
}

const cutLabWorkflow = "name: w\non:\n  pull_request:\n    paths: ['a/**']\njobs:\n  one:\n    runs-on: x\n    steps:\n      - run: 'true'\n"

func newCutLab(t *testing.T) *cutLab {
	for _, p := range []string{"yq", "jq", "flock"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("no " + p + " here")
		}
	}
	dir := t.TempDir()
	l := &cutLab{t: t, dir: dir, src: filepath.Join(dir, "gh"), ci: filepath.Join(dir, "ci"), here: filepath.Join(dir, "here"), bin: filepath.Join(dir, "bin")}
	put(t, filepath.Join(l.src, ".github", "workflows", "w.yaml"), cutLabWorkflow, 0o600)
	put(t, filepath.Join(l.src, ".github", "workflows", "cut-release-candidate.yaml"),
		"name: cut\non:\n  workflow_dispatch:\njobs:\n  one:\n    runs-on: x\n    steps:\n      - run: 'true'\n", 0o600)
	gitIn(t, l.src, "init", "-q", "-b", "main")
	commitIn(t, l.src, "base")
	put(t, filepath.Join(l.ci, "push", "x"), "", 0o600)
	gitIn(t, l.ci, "clone", "-q", "--bare", l.src, "repo.git")
	for _, f := range []string{"run-push.sh", "versions.env"} {
		put(t, filepath.Join(l.here, f), slurp(t, filepath.Join("..", f)), 0o600)
	}
	for _, f := range []string{"host-jobs.txt", "not-run.txt", "job-drop-push.txt"} {
		put(t, filepath.Join(l.here, f), "# none\n", 0o600)
	}
	put(t, filepath.Join(l.here, "push-run.txt"), "cut-release-candidate.yaml\n", 0o600)
	put(t, filepath.Join(l.here, "main-tests.txt"), "w.yaml\n", 0o600)
	put(t, filepath.Join(l.here, "run-workflow.sh"), "jq -r '.inputs.base // \"head\"' \"$1/event.json\" >> \"$D/cuts\"\n", 0o600)
	put(t, filepath.Join(l.bin, "curl"), "#!/bin/sh\necho '{\"owner\":{\"login\":\"test\"}}'\n", 0o700)
	put(t, filepath.Join(l.bin, "ownci"), "#!/bin/sh\n[ \"$1\" != results ] || exit 0\nOWNCI_TEST_COMMAND=1 exec "+os.Args[0]+" -test.run='^TestHoldAsCommand$' -- \"$@\"\n", 0o700)
	return l
}

func (l *cutLab) merge(path string) string {
	put(l.t, filepath.Join(l.src, path), path, 0o600)
	c := commitIn(l.t, l.src, "change "+path+" (#7)")
	gitIn(l.t, filepath.Join(l.ci, "repo.git"), "fetch", "-q", "origin", "+refs/heads/*:refs/heads/*")
	return c
}

func (l *cutLab) state(s string) { put(l.t, filepath.Join(l.ci, "main", "judge", "w.json"), s, 0o600) }

// cut dispatches the cut and returns the bases of the cuts that ran, the exit and the log.
func (l *cutLab) cut(args string) (ran string, code int, log string) {
	l.t.Helper()
	put(l.t, filepath.Join(l.dir, "cuts"), "", 0o600)
	log, code = runScript("sh \"$D/here/run-push.sh\" -dispatch cut-release-candidate.yaml "+args, l.bin, "D="+l.dir, "OWNCI_PUSH_CI="+l.ci, "OWNCI_PUSH_LOCKED=1")
	return strings.TrimSpace(slurp(l.t, filepath.Join(l.dir, "cuts"))), code, log
}

func (l *cutLab) heldCuts() string {
	b, _ := os.ReadFile(filepath.Join(l.ci, "push", "held-cuts"))
	return string(b)
}

// A release is cut only from a commit with a green run: "not known to be red" is not green.
func TestACutNeedsAGreenRunOfItsCommit(t *testing.T) {
	l := newCutLab(t)
	before := l.merge("a/0")
	b := l.merge("a/1")
	same := l.merge("b/1") // changes nothing of the test
	fixed := l.merge("a/2")
	res := func(pairs ...string) string {
		var rs []string
		for i := 0; i < len(pairs); i += 2 {
			rs = append(rs, `{"Commit":"`+pairs[i]+`","Verdict":"`+pairs[i+1]+`"}`)
		}
		return `"Results":[` + strings.Join(rs, ",") + `]}`
	}
	const g, r = mainGreen, mainRed
	for _, c := range []struct {
		name, state, args, says string
		runs                    bool
	}{
		{"the test never ran", "", "base=" + b, "has no green run yet", false},
		{"the test still runs on the batch", `{"Green":"` + before + `","Run":{"Commit":"` + b + `","Why":"head","Unit":"u"},` + res(before, g), "base=" + b, "the run of " + b[:12] + " goes on", false},
		{"every run of it hangs", `{"Green":"` + before + `","NoRun":19,` + res(before, g), "base=" + b, "the last 19 run(s) gave no verdict", false},
		{"it was red, its repair is green", `{"Green":"` + fixed + `",` + res(before, g, b, r, fixed, g), "base=" + b, "the last run of " + b[:12] + " was red", false},
		{"never run itself, a later change is green", `{"Green":"` + fixed + `",` + res(before, g, fixed, g), "base=" + b, "has no green run yet", false},
		{"commit= is asked too", `{"Green":"` + fixed + `",` + res(fixed, g), "commit=" + b, "has no green run yet", false},
		{"the red one is as the green one, and has not run again", `{"Green":"` + b + `",` + res(b, g, same, r), "base=" + b, "the last run of " + same[:12] + " was red", false},
		{"the state cannot be read", "{", "base=" + b, "HELD", false},
		{"main is red, the commit itself green", `{"Green":"` + b + `","Red":"` + fixed + `","Good":"` + b + `","Bad":"` + fixed + `",` + res(b, g, fixed, r), "base=" + b, "main is red at " + fixed[:12], false},
		{"green", `{"Green":"` + b + `",` + res(b, g), "base=" + b, b[:12] + " is green by the run of " + b[:12], true},
		{"no change of the test between it and the green one", `{"Green":"` + b + `",` + res(b, g), "base=" + same, same[:12] + " is green by the run of " + b[:12], true},
		{"main's head", `{"Green":"` + fixed + `",` + res(fixed, g), "", fixed[:12] + " is green", true},
		{"a dry run", "{", "dry_run=true", "", true},
	} {
		if c.state != "" {
			l.state(c.state)
		}
		ran, code, log := l.cut(c.args)
		if c.runs && (ran == "" || code != 0) || !c.runs && (ran != "" || code != 3) {
			t.Errorf("%s: exit %d, cuts %q\n%s", c.name, code, ran, log)
		}
		if c.args == "" && ran != fixed {
			t.Errorf("%s: cut from %q, judged on %s", c.name, ran, fixed)
		}
		if !strings.Contains(log, c.says) {
			t.Errorf("%s: the log has no %q\n%s", c.name, c.says, log)
		}
		// A hold is no failure of the chain: what was built stays built.
		if strings.Contains(log, "STOPPED at the first failure") {
			t.Errorf("%s: booked as a failure\n%s", c.name, log)
		}
	}
	if got := l.heldCuts(); got != "" {
		t.Errorf("cuts without release=true wait: %q", got)
	}
}

// A held release waits for the verdict of its commit, which runs before a newer one, and is then
// started again; a started one drops the older ones.
func TestAHeldCutStartsOnceItsCommitIsGreen(t *testing.T) {
	l := newCutLab(t)
	b := l.merge("a/1")
	args := "base=" + b + " release=true"
	if ran, code, log := l.cut(args); ran != "" || code != 3 {
		t.Fatalf("exit %d, cuts %q\n%s", code, ran, log)
	}
	if want := b + " cut-release-candidate.yaml " + args + "\n"; l.heldCuts() != want {
		t.Fatalf("waiting: %q, want %q", l.heldCuts(), want)
	}
	newer := l.merge("a/2")
	put(t, filepath.Join(l.ci, "push", "last-main"), newer+"\n", 0o600)
	l.merge("a/3") // no chain builds it yet
	run := 0
	poll := func(state string) string {
		t.Helper()
		if state != "" {
			run++
			d := filepath.Join(l.dir, "run-"+strings.Repeat("i", run))
			put(t, filepath.Join(d, "selection.tsv"), "run\tw.yaml\tone\thost\tone\t-\t-\tx\n", 0o600)
			put(t, filepath.Join(d, "results.tsv"), "w.yaml\tone\t"+state+"\t9\t-\t1\tone\t1\n", 0o600)
			put(t, filepath.Join(l.ci, "main", "judge", "w.run"), d+"\n", 0o600)
		}
		put(t, filepath.Join(l.dir, "active"), "", 0o600)
		var out strings.Builder
		if code := runMainJudge([]string{"-ci", l.ci, "-tests", filepath.Join(l.here, "main-tests.txt"), "-active", filepath.Join(l.dir, "active")}, &out, &out); code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
		return out.String()
	}
	if out := poll(""); !strings.Contains(out, "start w.yaml "+b+" ") || strings.Contains(out, "cut ") {
		t.Fatalf("the held commit is not the first to run: %s", out)
	}
	out := poll("success")
	if !strings.Contains(out, "cut ownci-push-"+b[:8]+"-held cut-release-candidate.yaml "+args+"\n") {
		t.Fatalf("the held cut is not started: %s", out)
	}
	if !strings.Contains(out, "start w.yaml "+newer+" ") {
		t.Fatalf("the commit of the newest chain does not run next: %s", out)
	}
	if ran, code, log := l.cut(args); ran != b || code != 0 {
		t.Fatalf("exit %d, cuts %q\n%s", code, ran, log)
	}
	if got := l.heldCuts(); got != "" {
		t.Errorf("still waiting: %q", got)
	}
}

// A cut that names no commit is judged on main's head of that moment, and waits for that commit: main moves
// on while it waits, and neither the cut nor the hold moves with it.
func TestACutThatNamesNoCommitKeepsTheJudgedOne(t *testing.T) {
	l := newCutLab(t)
	judged := l.merge("a/1")
	if ran, code, log := l.cut("release=true"); ran != "" || code != 3 {
		t.Fatalf("exit %d, cuts %q\n%s", code, ran, log)
	}
	args := "release=true base=" + judged
	if want := judged + " cut-release-candidate.yaml " + args + "\n"; l.heldCuts() != want {
		t.Fatalf("waiting: %q, want %q", l.heldCuts(), want)
	}
	next := l.merge("a/2")
	l.state(`{"Green":"` + judged + `","Run":{"Commit":"` + next + `","Why":"head","Unit":"u"},"Results":[{"Commit":"` + judged + `","Verdict":"green"}]}`)
	poll := func() string {
		t.Helper()
		put(t, filepath.Join(l.dir, "active"), "u.service\n", 0o600)
		var out strings.Builder
		if code := runMainJudge([]string{"-ci", l.ci, "-tests", filepath.Join(l.here, "main-tests.txt"), "-active", filepath.Join(l.dir, "active")}, &out, &out); code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
		return out.String()
	}
	_, line, _ := strings.Cut(poll(), " cut-release-candidate.yaml ")
	if line, _, _ = strings.Cut(line, "\n"); line != args {
		t.Fatalf("the poll starts the cut with %q, want %q", line, args)
	}
	if ran, code, log := l.cut(line); ran != judged || code != 0 {
		t.Fatalf("exit %d, cut from %q, want the judged %s\n%s", code, ran, judged, log)
	}
	if out := poll(); strings.Contains(out, "cut ownci-push") || l.heldCuts() != "" {
		t.Errorf("started, and still waiting: %q\n%s", l.heldCuts(), out)
	}
}

// A cut that starts holds everything an older one would have released; a newer one still waits.
func TestAStartedCutDropsTheOlderHeldOnes(t *testing.T) {
	l := newCutLab(t)
	var c [4]string
	for i := range c {
		c[i] = l.merge("a/" + string(rune('1'+i)))
		if i == 2 {
			continue // the one that will start never waited
		}
		if ran, code, log := l.cut("base=" + c[i] + " release=true"); ran != "" || code != 3 {
			t.Fatalf("exit %d, cuts %q\n%s", code, ran, log)
		}
	}
	if n := strings.Count(l.heldCuts(), "\n"); n != 3 {
		t.Fatalf("%d cuts wait, want 3: %q", n, l.heldCuts())
	}
	l.state(`{"Green":"` + c[2] + `","Results":[{"Commit":"` + c[2] + `","Verdict":"green"}]}`)
	if ran, code, log := l.cut("base=" + c[2] + " release=true"); ran != c[2] || code != 0 {
		t.Fatalf("exit %d, cuts %q\n%s", code, ran, log)
	}
	if want := c[3] + " cut-release-candidate.yaml base=" + c[3] + " release=true\n"; l.heldCuts() != want {
		t.Errorf("waiting: %q, want only the newer one %q", l.heldCuts(), want)
	}
}

// The log of a chain that held its cut has an end, and it is not green.
func TestTheChainJudgeReadsAHeldChain(t *testing.T) {
	l := newCutLab(t)
	b := l.merge("a/1")
	_, code, log := l.cut("base=" + b + " release=true")
	f := filepath.Join(l.dir, "chain.log")
	put(t, f, log, 0o600)
	var out strings.Builder
	if got := runChainJudge([]string{"-log", f, "-workflow", "cut-release-candidate.yaml"}, &out, &out); code != 3 || got != chainRed || !strings.Contains(out.String(), "ENDED WITH A HELD CUT") {
		t.Errorf("the chain ended %d, the judge says %d, want %d with the reason:\n%s\n%s", code, got, chainRed, out.String(), log)
	}
}

// The part of poll.sh: it starts the run and the cut main-judge names, the cut not beside a chain.
func TestPollStartsWhatMainJudgeNames(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock here")
	}
	poll := slurp(t, filepath.Join("..", "poll.sh"))
	_, block, ok := strings.Cut(poll, "\n# FND-663: the long tests on main.")
	block, _, end := strings.Cut(block, "\nfi\n")
	if !ok || !end {
		t.Fatal("poll.sh has no part for the long tests on main")
	}
	if strings.Index(poll, "# FND-663: the long tests on main.") > strings.Index(poll, `"$here/run-push.sh" "$target"`) {
		t.Error("the chain of the next batch starts before a cut that waited")
	}
	for _, c := range []struct{ name, env, chain, want string }{
		{"both", "DRY=0", "", "--unit=ownci-main-w-c1 .* -commit c1 w.yaml\n--unit=ownci-push-c0-held .*run-push.sh -dispatch cut.yaml base=c0 release=true\n"},
		{"a chain runs", "DRY=0", "ownci-push-x.service", "--unit=ownci-main-w-c1 .* -commit c1 w.yaml\n"},
		{"the dry mode", "DRY=1", "", ""},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		put(t, filepath.Join(bin, "git"), "#!/bin/sh\n", 0o700)
		put(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\ncase \"$2\" in 'ownci-push-*') printf '%s' \"$CHAIN\" ;; esac\n", 0o700)
		put(t, filepath.Join(bin, "systemd-run"), "#!/bin/sh\necho \"$*\" | sed 's/^--quiet //; s#OWNCI_MAIN_RECORD=.*/w.run#& #' >> \"$D/started\"\n", 0o700)
		put(t, filepath.Join(bin, "ownci"), "#!/bin/sh\nprintf '%s\\n' 'w.yaml: runs on c1 (head)' 'start w.yaml c1 ownci-main-w-c1' 'cut ownci-push-c0-held cut.yaml base=c0 release=true'\n", 0o700)
		put(t, filepath.Join(dir, "started"), "", 0o600)
		out, code := runScript("log() { echo \"$*\"; }\nmain_head=c1 CI=$D here=$D tmp=$D\n"+block+"\nfi\n", bin, "D="+dir, c.env, "CHAIN="+c.chain)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", c.name, code, out)
		}
		got, want := strings.Split(slurp(t, filepath.Join(dir, "started")), "\n"), strings.Split(c.want, "\n")
		same := len(got) == len(want)
		for i := 0; same && i < len(want); i++ {
			head, tail, _ := strings.Cut(want[i], " .*")
			same = strings.HasPrefix(got[i], head) && strings.HasSuffix(got[i], tail)
		}
		if !same {
			t.Errorf("%s: started %q, want %q\n%s", c.name, got, want, out)
		}
	}
}
