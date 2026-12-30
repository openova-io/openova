package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The output of a workflow that was handed to another machine and died in its first second,
// because another job was writing yq there: act never ran.
const busyOutput = "light-remote: w.yaml runs on other-1 (ownci-wf-1-abc-w)\n" +
	"/opt/ownci/src/run-workflow.sh: 55: yq: Text file busy\n" +
	"light-remote: w.yaml ended on other-1 (exit 0)\n"

func put(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func slurp(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- a file of this test's own folder, or a script of this tool
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// unrunRound makes a run folder: w.yaml has the jobs one, two and a matrix job, v.yaml another.
func unrunRound(t *testing.T, results, output string) (run, logdir string) {
	t.Helper()
	logdir = t.TempDir()
	run = filepath.Join(logdir, "run-1")
	put(t, filepath.Join(run, "selection.tsv"), "run\tw.yaml\ta\tlight\tone\t-\t-\tx\n"+
		"run\tw.yaml\tb\tlight\ttwo\t-\t-\tx\n"+
		"run\tw.yaml\tm\tlight\tm ${{ matrix.p }}\tp\t-\tx\n"+
		"run\tv.yaml\tc\tlight\tother\t-\t-\tx\n", 0o600)
	if results != "" {
		put(t, filepath.Join(run, "results.tsv"), results, 0o600)
	}
	if output != "" {
		put(t, filepath.Join(run, "out-w.txt"), output, 0o600)
	}
	return run, logdir
}

func TestAWorkflowThatDidNotRunGetsAFinalStateForEveryJob(t *testing.T) {
	run, logdir := unrunRound(t, "", busyOutput)
	p := newPoster("o/r", "sha", "", true)
	err := unrun(p, run, "w.yaml", "r", 0)
	if err == nil || !strings.Contains(err.Error(), "3 job(s)") || !strings.Contains(err.Error(), "Text file busy") {
		t.Fatalf("the round's log line: %v", err)
	}
	want := "error: the workflow did not run: /opt/ownci/src/run-workflow.sh: 55: yq: Text file busy"
	for _, ctx := range []string{"one", "two"} {
		if got := p.lastPosted(ctx); got != want {
			t.Errorf("%s: %q, want %q", ctx, got, want)
		}
		if s, _ := stateOf(t, logdir, ctx); s != "error" {
			t.Errorf("%s: state %s", ctx, s)
		}
	}
	if got := p.lastPosted("other"); got != "" {
		t.Errorf("a job of another workflow got %q", got)
	}
	// The round's own check reads the same: judged, and not passed.
	args := []string{"-file", filepath.Join(run, "results.tsv"), "-workflow", "w.yaml", "-select", filepath.Join(run, "selection.tsv"), "-check"}
	if err := runResults(args); err == nil {
		t.Error("ownci results -check passes a workflow that did not run")
	}
	if err := unrun(p, run, "w.yaml", "r", 0); err != nil {
		t.Errorf("every job has its final state now: %v", err)
	}
}

func TestUnrunJudgesOnlyWhatIsLeft(t *testing.T) {
	start := "w.yaml\t\tstart\t0\tl\t1\t\n"
	one := "w.yaml\tone\tsuccess\t3\tl\t1\ta\n"
	rest := "w.yaml\ttwo\tfailure\t3\tl\t1\tb\nw.yaml\tm x\tsuccess\t3\tl\t1\tm\n"
	for _, c := range []struct {
		name, results, output string
		code                  int
		stopped               bool
		there                 string
		want                  map[string]string // context: the status posted, "" for none
	}{
		{name: "every job is judged", results: start + one + rest, code: 1, want: map[string]string{"one": "", "two": ""}},
		{name: "act began and died", results: start + one, output: "light-remote: x\nact: killed\n", code: 137,
			want: map[string]string{"one": "", "two": "error: the workflow ended (exit 137) without judging this job: act: killed"}},
		{name: "the latest try judged less than the one before", results: start + one + rest + "w.yaml\t\tstart\t0\tl\t2\t\nw.yaml\tone\tsuccess\t3\tl\t2\ta\n", output: "act: killed\n", code: 1,
			want: map[string]string{"one": "", "two": "error: the workflow ended (exit 1) without judging this job: act: killed"}},
		{name: "no output", code: 127, want: map[string]string{"one": "error: the workflow did not run: no output; exit code 127"}},
		{name: "a note of run-workflow.sh is the reason", output: "light-remote: a\nrun-workflow: a secret is missing\nlight-remote: b\n", code: 2,
			want: map[string]string{"one": "error: the workflow did not run: run-workflow: a secret is missing"}},
		{name: "stopped with its run", code: stoppedCode, want: map[string]string{"one": "", "two": ""}},
		{name: "stopped on another machine, its run goes on", results: start + one, output: "x\n", code: stoppedCode, there: "the workflow was stopped on m\n",
			want: map[string]string{"one": "", "two": "error: the workflow was stopped on m"}},
		{name: "stopped there, then the run too", code: stoppedCode, stopped: true, there: "the workflow was stopped on m\n", want: map[string]string{"one": "", "two": ""}},
		{name: "the run was stopped", code: 1, stopped: true, want: map[string]string{"one": "", "two": ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run, _ := unrunRound(t, c.results, c.output)
			if c.stopped {
				put(t, filepath.Join(run, "stopped"), "", 0o600)
			}
			if c.there != "" {
				put(t, filepath.Join(run, ".stopped-w"), c.there, 0o600)
			}
			p := newPoster("o/r", "sha", "", true)
			err := unrun(p, run, "w.yaml", "r", c.code)
			posted := false
			for ctx, want := range c.want {
				if got := p.lastPosted(ctx); got != want {
					t.Errorf("%s: %q, want %q", ctx, got, want)
				}
				posted = posted || want != ""
			}
			if (err != nil) != posted {
				t.Errorf("error %v, statuses posted: %v", err, posted)
			}
			// What was written is of the latest try: nothing is left.
			if err := unrun(p, run, "w.yaml", "r", 1); posted && err != nil {
				t.Errorf("a second look finds %v", err)
			}
		})
	}
}

// part returns the lines of text from the first one that starts with from to the next one that
// starts with to, both included.
func part(t *testing.T, text, from, to string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, from) {
			continue
		}
		for j := i; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], to) {
				return strings.Join(lines[i:j+1], "\n")
			}
		}
	}
	t.Fatalf("no part from %q to %q", from, to)
	return ""
}

// runScript runs a shell script with the stand-ins of bin first on its PATH.
func runScript(script, bin string, env ...string) (out string, code int) {
	cmd := exec.Command("/bin/sh", "-c", script) // #nosec G204 -- a script of the runner of this tree
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + bin}, env...)
	b, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState == nil {
		return err.Error(), -1
	}
	return string(b), cmd.ProcessState.ExitCode()
}

// A workflow whose name cannot be read stops with a non-zero exit and says so. yq is a program
// open for writing here, as it was on the machine: the kernel refuses to start it.
func TestRunWorkflowStopsWhenTheNameCannotBeRead(t *testing.T) {
	bin := t.TempDir()
	yq := filepath.Join(bin, "yq")
	self, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("no program to stand for yq: %v", err)
	}
	src, err := os.Open(self) // #nosec G304 -- the machine's own true
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	busy, err := os.OpenFile(yq, os.O_CREATE|os.O_WRONLY, 0o700) // #nosec G304,G302 -- a program in this test's own folder
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	if _, err := io.Copy(busy, src); err != nil {
		t.Fatal(err)
	}
	read := part(t, slurp(t, "../run-workflow.sh"), `WF_NAME="$(yq`, `[ -n "$WF_NAME" ]`)
	// One yq on the PATH, as on the machine: a shell passes over a busy program to the next one.
	out, code := runScript("set -eu\n"+read+"\necho went on\n", bin, "PATH="+bin, "wf=w.yaml", "file=w.yaml")
	if code == 0 || strings.Contains(out, "went on") {
		t.Errorf("exit %d, %q", code, out)
	}
	if !strings.Contains(out, "busy") || !strings.Contains(out, "run-workflow: the name of w.yaml could not be read") {
		t.Errorf("the output does not say why: %q", out)
	}
}

// Stand-ins for the other machine, which is this folder: ssh runs the command here, and
// systemd-run and systemctl keep a unit as systemd does: a transient unit that succeeded is
// unloaded when it ends, one that failed stays until reset-failed, or is unloaded too with
// --collect; show answers for an unloaded unit with the defaults.
var otherMachine = map[string]string{
	"ssh":   "#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n",
	"ownci": "#!/bin/sh\nexit 0\n",
	"rsync": `#!/bin/sh
for a; do from="$to"; to="$a"; done
from="${from#root@*:}"; to="${to#root@*:}"
[ "$from" = "$to" ] || cp "$from" "$to"
`,
	"systemd-run": `#!/bin/sh
collect=no
for a; do
  case "$a" in
  --collect) collect=yes ;;
  --unit=*) u="${a#--unit=}" ;;
  --property=StandardOutput=file:*) out="${a#--property=StandardOutput=file:}" ;;
  esac
done
[ ! -e "$UNITS/$u" ] || { echo "Unit $u was already loaded" >&2; exit 1; }
echo "$*" > "$UNITS/.args"
sh -c "$WORKFLOW" > "$out" 2>&1
rc=$?
if [ "$rc" != 0 ] && [ "$collect" = no ]; then
  if [ "$rc" -gt 128 ]; then echo "2 $((rc - 128))"; else echo "1 $rc"; fi > "$UNITS/$u"
fi
exit 0
`,
	"systemctl": `#!/bin/sh
verb="$1"; value=no; props=""; u=""
shift
while [ $# -gt 0 ]; do
  case "$1" in
  -p) props="$props $2"; shift ;;
  --value) value=yes ;;
  *) u="$1" ;;
  esac
  shift
done
case "$verb" in
is-active) if [ -e "$UNITS/$u" ]; then echo failed; else echo inactive; fi; exit 3 ;;
reset-failed) [ -e "$UNITS/$u" ] || exit 1; rm "$UNITS/$u" ;;
show)
  c=0; s=0
  [ ! -e "$UNITS/$u" ] || read -r c s < "$UNITS/$u"
  for p in $props; do
    case "$p" in ExecMainCode) v="$c" ;; *) v="$s" ;; esac
    if [ "$value" = yes ]; then echo "$v"; else echo "$p=$v"; fi
  done ;;
esac
`,
}

// lightRemote puts light-remote.sh with its stand-ins into dir, for the run folder run; here is the
// run-workflow.sh of this machine. A wait between two looks takes no time.
func lightRemote(t *testing.T, dir, run, here string) (bin, units, script string) {
	t.Helper()
	bin, units, script = filepath.Join(dir, "bin"), filepath.Join(dir, "units"), filepath.Join(dir, "opt", "light-remote.sh")
	for name, text := range otherMachine {
		put(t, filepath.Join(bin, name), text, 0o700)
	}
	put(t, filepath.Join(dir, "key"), "k", 0o600)
	put(t, filepath.Join(dir, "machines"), "other-1 192.0.2.1 light\n", 0o600)
	put(t, filepath.Join(dir, "installed"), "", 0o600)
	put(t, filepath.Join(units, ".keep"), "", 0o600)
	put(t, filepath.Join(run, "head.env"), "PR=1\nHEAD_SHA=0123456789abcdef\n", 0o600)
	put(t, filepath.Join(run, "src", ".keep"), "", 0o600)
	put(t, filepath.Join(dir, "opt", "run-workflow.sh"), here, 0o600)
	text := slurp(t, "../light-remote.sh")
	for from, to := range map[string]string{
		"/root/.ssh/ownci_workers": filepath.Join(dir, "key"),
		"/etc/ownci/machines":      filepath.Join(dir, "machines"),
		"/var/lib/ci/.installed":   filepath.Join(dir, "installed"),
		"  sleep 15\n":             "",
	} {
		if !strings.Contains(text, from) {
			t.Fatalf("light-remote.sh no longer has %q", from)
		}
		text = strings.ReplaceAll(text, from, to)
	}
	put(t, script, text, 0o600)
	return bin, units, script
}

func TestLightRemoteReturnsHowTheWorkflowEnded(t *testing.T) {
	for _, c := range []struct {
		name, workflow string
		leftover       bool
		code           int
		mode           string // "" = light
		says           string
	}{
		{name: "it succeeded", workflow: "echo done", code: 0},
		{name: "it died before it ran", workflow: "echo 'yq: Text file busy'; exit 1", code: 1},
		{name: "it asks for something", workflow: "exit 2", code: 2},
		{name: "it was killed", workflow: "kill -9 $$", code: 137},
		{name: "it was stopped there, not with this run", workflow: "kill -15 $$", code: 143, says: "w.yaml was stopped on other-1"},
		{name: "it answers a stop itself", workflow: "exit 143", code: 143, says: "w.yaml was stopped on other-1"},
		{name: "its lease ran out, and the contact is back", workflow: ": > \"$LEASE.lost\"; exit 143", code: 99, says: "ran here"},
		{name: "it ended by itself as its lease ran out", workflow: ": > \"$LEASE.lost\"; exit 3", code: 3},
		{name: "an earlier run's failed unit has its name", workflow: "echo done", leftover: true, code: 0},
		{name: "a host workflow", workflow: "echo done", code: 0, mode: "host"},
		{name: "a host workflow gives its place up there", workflow: "exit 77", code: 77, mode: "host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			run := filepath.Join(dir, "work", "run-1")
			put(t, filepath.Join(run, "results.tsv"), "", 0o600)
			bin, units, script := lightRemote(t, dir, run, "echo ran here; exit 99\n")
			if c.leftover {
				put(t, filepath.Join(units, "ownci-wf-1-0123456789ab-w-1"), "1 1\n", 0o600)
			}
			out, code := runScript("sh '"+script+"' '"+run+"' w.yaml 1 other-1 "+c.mode, bin, "UNITS="+units, "WORKFLOW="+c.workflow, "LEASE="+filepath.Join(run, ".lease-w"),
				"OWNCI_HOST_SINCE=1700000000", "OWNCI_HOST_REPICK=120")
			if code != c.code {
				t.Errorf("exit %d, want %d:\n%s", code, c.code, out)
			}
			if !strings.Contains(out, "light-remote: w.yaml ended on other-1") || !strings.Contains(out, c.says) {
				t.Errorf("output:\n%s", out)
			}
			mode := c.mode
			if mode == "" {
				mode = "light"
			}
			args := slurp(t, filepath.Join(units, ".args"))
			for _, want := range []string{"run-workflow.sh " + run + " w.yaml " + mode + " 1", "OWNCI_HOST_SINCE=1700000000", "OWNCI_HOST_REPICK=120"} {
				if !strings.Contains(args, want) {
					t.Errorf("the unit was started without %q:\n%s", want, args)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(units, "ownci-*")); len(left) != 0 {
				t.Errorf("the unit is left behind: %v", left)
			}
			if left, _ := filepath.Glob(filepath.Join(run, ".lease-*")); len(left) != 0 {
				t.Errorf("the lease is left behind: %v", left)
			}
			_, err := os.Stat(filepath.Join(run, ".stopped-w"))
			if (err == nil) != (c.code == stoppedCode) {
				t.Errorf("the word for ownci unrun that it was stopped there: %v", err)
			}
		})
	}
}

// The other machine has a results.tsv of its own here. When its unit was ended by its lease, the
// workflow runs again on this machine, from try 1: nothing the ended one wrote may be judged.
func TestAWorkflowEndedByItsLeaseLeavesNoResult(t *testing.T) {
	good := func(try string) string {
		return "w.yaml\t\tstart\t0\tl\t" + try + "\t\nw.yaml\tone\tsuccess\t3\tl\t" + try + "\ta\n" +
			"w.yaml\ttwo\tsuccess\t3\tl\t" + try + "\tb\nw.yaml\tm x\tsuccess\t3\tl\t" + try + "\tm\n"
	}
	for _, c := range []struct {
		name, there, end string
		ranHere          bool
	}{
		{"it was on its second try", "w.yaml\t\tstart\t0\tl\t2\t\nw.yaml\tone\tfailure\t3\tl\t2\ta\n", ": > \"$LEASE.lost\"; exit 143", true},
		{"it did not end in time", "w.yaml\t\tstart\t0\tl\t2\t\n", ": > \"$LEASE.lost\"; kill -9 $$", true},
		{"a matrix job was judged under its unexpanded name", "w.yaml\t\tstart\t0\tl\t1\t\nw.yaml\tm ${{ matrix.p }}\tfailure\t0\tl\t1\tm\n", ": > \"$LEASE.lost\"; exit 143", true},
		{"it ended by itself: its results count", good("2"), "exit 0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run, _ := unrunRound(t, "", "")
			dir := t.TempDir()
			put(t, filepath.Join(dir, "good"), good("1"), 0o600)
			put(t, filepath.Join(dir, "there"), c.there, 0o600)
			bin, units, script := lightRemote(t, dir, run, "echo ran here; cat '"+dir+"/good' >> \"$1/results.tsv\"\n")
			put(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nfor last; do :; done\nexec sh -c \"$(printf '%s' \"$last\" | sed 's#/results[.]tsv#/results.there#g')\"\n", 0o700)
			out, code := runScript("sh '"+script+"' '"+run+"' w.yaml 1 other-1", bin, "UNITS="+units, "LEASE="+filepath.Join(run, ".lease-w"),
				"WORKFLOW=cat '"+dir+"/there' >> '"+run+"/results.there'; "+c.end)
			if code != 0 || strings.Contains(out, "ran here") != c.ranHere {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			rs, err := latestResults(filepath.Join(run, "results.tsv"))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range rs {
				got[r.Context] = r.State
			}
			if len(got) != 3 || got["one"] != "success" || got["two"] != "success" || got["m x"] != "success" {
				t.Errorf("the jobs read %v", got)
			}
			if err := unrun(newPoster("o/r", "sha", "", true), run, "w.yaml", "r", code); err != nil {
				t.Errorf("ownci unrun: %v", err)
			}
			args := []string{"-file", filepath.Join(run, "results.tsv"), "-workflow", "w.yaml", "-select", filepath.Join(run, "selection.tsv"), "-check"}
			if err := runResults(args); err != nil {
				t.Errorf("ownci results -check: %v", err)
			}
		})
	}
}

// The lease loop with stand-ins: each word of looks is what one look finds, a fresh lease or none.
func TestTheLeaseEndsTheUnitAfterTwoLooksWithoutIt(t *testing.T) {
	line := part(t, slurp(t, "../light-remote.sh"), "lease_loop=", "lease_loop=")
	for looks, want := range map[string]string{
		"fresh fresh":           "",
		"fresh none fresh none": "",
		"none none":             "stop --no-block u\n",
		"none fresh none none":  "stop --no-block u\n",
	} {
		t.Run(looks, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			put(t, filepath.Join(dir, "looks"), strings.ReplaceAll(looks, " ", "\n")+"\n", 0o600)
			put(t, filepath.Join(dir, "stops"), "", 0o600)
			put(t, filepath.Join(bin, "sleep"), "#!/bin/sh\nhead -n 1 \"$DIR/looks\" > \"$DIR/now\"\nsed -i 1d \"$DIR/looks\"\n[ -s \"$DIR/now\" ]\n", 0o700)
			put(t, filepath.Join(bin, "find"), "#!/bin/sh\ngrep fresh \"$DIR/now\"\n", 0o700)
			put(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho \"$*\" >> \"$DIR/stops\"\n", 0o700)
			out, _ := runScript(line+"\nsh -c \"$lease_loop\" lease \"$DIR/lease\" 180 u", bin, "DIR="+dir)
			if got := slurp(t, filepath.Join(dir, "stops")); got != want || out != "" {
				t.Errorf("stops %q, want %q; output %q", got, want, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "lease.lost")); (err == nil) != (want != "") {
				t.Errorf("the word that the lease ended it: %v", err)
			}
		})
	}
}

// The part of run-pr.sh that runs the light workflows, with a workflow whose runner died and
// said it was well: the round's log says "failed", and why.
func TestTheRoundSaysThatALightWorkflowDidNotRun(t *testing.T) {
	block := part(t, slurp(t, "../run-pr.sh"), "base_port=", `' sh "$run" "$here"`)
	for _, c := range []struct {
		name, output, results, end string
	}{
		{"it did not run", busyOutput, "", "w.yaml failed"},
		{"it ran", "ok\n", "w.yaml\tone\tsuccess\t1\tl\t1\ta\nw.yaml\ttwo\tsuccess\t1\tl\t1\tb\nw.yaml\tm x\tsuccess\t1\tl\t1\tm\n", "w.yaml ok"},
	} {
		t.Run(c.name, func(t *testing.T) {
			run, logdir := unrunRound(t, "", "")
			dir := t.TempDir()
			here, bin := filepath.Join(dir, "here"), filepath.Join(dir, "bin")
			put(t, filepath.Join(run, "light-workflows.txt"), "w.yaml\n", 0o600)
			put(t, filepath.Join(dir, "output"), c.output, 0o600)
			put(t, filepath.Join(dir, "results"), c.results, 0o600)
			put(t, filepath.Join(here, "light-run.sh"), "cat '"+dir+"/output'\ncat '"+dir+"/results' >> \"$1/results.tsv\"\n", 0o600)
			// The tool itself, which here posts nothing (-dry).
			build := exec.Command("go", "build", "-o", filepath.Join(dir, "ownci"), ".") // #nosec G204 -- this package
			if b, err := build.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, b)
			}
			put(t, filepath.Join(bin, "ownci"), "#!/bin/sh\nexec '"+dir+"/ownci' \"$@\" -dry\n", 0o700)
			out, code := runScript("set -eu\n"+block, bin, "run="+run, "here="+here, "CI="+dir, "REPO=o/r", "head_sha=0", "PARALLEL=2")
			if code != 0 || !strings.Contains(out, "end   "+c.end) {
				t.Errorf("exit %d, the round's log:\n%s", code, out)
			}
			s, desc := stateOf(t, logdir, "one")
			if c.results != "" {
				if s != "(none)" {
					t.Errorf("a judged job got %s %q", s, desc)
				}
				return
			}
			if s != "error" || !strings.Contains(desc, "the workflow did not run") || !strings.Contains(desc, "Text file busy") {
				t.Errorf("one: %s %q", s, desc)
			}
			if !strings.Contains(out, "Text file busy") {
				t.Errorf("the round's log does not say why:\n%s", out)
			}
		})
	}
}
