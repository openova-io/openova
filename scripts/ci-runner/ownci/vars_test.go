package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// fileUID is the uid that owns path: the tests' stand-in for root as the owner of the
// variables file, taken from the file itself so no conversion of os.Getuid is needed.
func fileUID(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no owner for %s", path)
	}
	return st.Uid
}

// writeVarsFixture writes a variables list and a variables file (mode 0600) and returns their
// paths and the uid that owns them.
func writeVarsFixture(t *testing.T, list, vals string) (string, string, uint32) {
	t.Helper()
	d := t.TempDir()
	lp := filepath.Join(d, "push-vars.txt")
	vp := filepath.Join(d, "vars")
	if err := os.WriteFile(lp, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vp, []byte(vals), 0o600); err != nil {
		t.Fatal(err)
	}
	return lp, vp, fileUID(t, vp)
}

func runVarsTest(t *testing.T, owner uint32, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := runVarsAs(args, &out, &errb, owner)
	return code, out.String(), errb.String()
}

func TestParseVarsListRefusals(t *testing.T) {
	for _, c := range []struct{ list, want string }{
		{"* TRAIN_SSH_PUBLIC_KEY\n", "named for every workflow (*)"},
		{"release-flight.yaml\n", `want "<workflow file> <NAME>"`},
		{"release-flight.yaml A B\n", `want "<workflow file> <NAME>"`},
		{"release-flight A\n", "is not a workflow file"},
		{"release-flight.yaml lower\n", "is not a variable name"},
	} {
		if _, err := parseVarsList(strings.NewReader("# comment\n\n"+c.list), "push-vars.txt"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an error with %q", c.list, err, c.want)
		}
	}
	got, err := parseVarsList(strings.NewReader("# x\na.yaml ONE\nb.yml TWO\n"), "push-vars.txt")
	if err != nil || len(got) != 2 || got[0] != (varLine{"a.yaml", "ONE", 2}) || got[1] != (varLine{"b.yml", "TWO", 3}) {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestVarsPushModeGivesTheNamedValues(t *testing.T) {
	lp, vp, uid := writeVarsFixture(t,
		"flight.yaml TRAIN_SSH_PUBLIC_KEY\nflight.yaml GATE_PARENT_RESOURCES\nother.yaml OTHER_ONLY\n",
		"# values\nGATE_PARENT_RESOURCES=a b,c\nTRAIN_SSH_PUBLIC_KEY=ssh-ed25519 AAAA x=y\nOTHER_ONLY=nope\n")
	for _, ev := range []string{"push", "workflow_dispatch"} {
		code, out, errs := runVarsTest(t, uid, "-list", lp, "-file", vp, "-workflow", "flight.yaml", "-event-name", ev)
		want := "TRAIN_SSH_PUBLIC_KEY=ssh-ed25519 AAAA x=y\nGATE_PARENT_RESOURCES=a b,c\n"
		if code != 0 || out != want || errs != "" {
			t.Fatalf("%s: exit %d out %q err %q, want %q", ev, code, out, errs, want)
		}
	}
}

func TestVarsPullRequestGetsNothing(t *testing.T) {
	lp, vp, uid := writeVarsFixture(t, "flight.yaml TRAIN_SSH_PUBLIC_KEY\n", "TRAIN_SSH_PUBLIC_KEY=k\n")
	for _, file := range []string{vp, filepath.Join(t.TempDir(), "absent")} {
		code, out, errs := runVarsTest(t, uid, "-list", lp, "-file", file, "-workflow", "flight.yaml", "-event-name", "pull_request")
		if code != 0 || out != "" || errs != "" {
			t.Fatalf("pull_request with %s: exit %d out %q err %q, want nothing", file, code, out, errs)
		}
	}
	// Not even the list is opened for a pull request.
	code, out, _ := runVarsTest(t, uid, "-list", filepath.Join(t.TempDir(), "absent"), "-file", vp, "-workflow", "flight.yaml", "-event-name", "pull_request")
	if code != 0 || out != "" {
		t.Fatalf("pull_request without a list: exit %d out %q", code, out)
	}
}

func TestVarsWorkflowThatNamesNoneNeedsNoFile(t *testing.T) {
	lp, _, uid := writeVarsFixture(t, "flight.yaml TRAIN_SSH_PUBLIC_KEY\n", "")
	code, out, errs := runVarsTest(t, uid, "-list", lp, "-file", filepath.Join(t.TempDir(), "absent"), "-workflow", "ci.yaml", "-event-name", "push")
	if code != 0 || out != "" || errs != "" {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
}

func TestVarsRefusesBeforeAnyJob(t *testing.T) {
	lp, vp, uid := writeVarsFixture(t, "flight.yaml TRAIN_SSH_PUBLIC_KEY\nflight.yaml GATE_PARENT_RESOURCES\n", "TRAIN_SSH_PUBLIC_KEY=k\nGATE_PARENT_RESOURCES=\n")
	args := func(file string) []string {
		return []string{"-list", lp, "-file", file, "-workflow", "flight.yaml", "-event-name", "workflow_dispatch"}
	}
	absent := filepath.Join(t.TempDir(), "vars")
	for _, c := range []struct {
		name  string
		owner uint32
		file  string
		want  string
	}{
		{"missing variable", uid, vp, "the variable GATE_PARENT_RESOURCES of flight.yaml is missing from " + vp},
		{"missing file", uid, absent, "the variables file " + absent + " is missing"},
		{"not the owner's", uid + 1, vp, "is not owned by uid"},
	} {
		code, out, errs := runVarsTest(t, c.owner, args(c.file)...)
		if code != 2 || out != "" || !strings.Contains(errs, c.want) {
			t.Errorf("%s: exit %d out %q err %q, want exit 2 and %q", c.name, code, out, errs, c.want)
		}
		if strings.Contains(errs, "=k") {
			t.Errorf("%s: a value is in the message: %q", c.name, errs)
		}
	}
	chmodOnPurpose(t, vp, 0o620)
	code, out, errs := runVarsTest(t, uid, args(vp)...)
	if code != 2 || out != "" || !strings.Contains(errs, "can be written by others") {
		t.Fatalf("mode 0666: exit %d out %q err %q", code, out, errs)
	}
	code, _, errs = runVarsTest(t, uid, "-list", lp, "-workflow", "flight.yaml", "-event-name", "push")
	if code != 2 || !strings.Contains(errs, "usage: ownci vars") {
		t.Fatalf("no -file: exit %d err %q", code, errs)
	}
}

// A value act would cut or carry on (a carriage return, a NUL) refuses the run, and the message
// never holds the value.
func TestVarsRefusesACarriageReturnOrANul(t *testing.T) {
	for _, vals := range []string{
		"TRAIN_SSH_PUBLIC_KEY=ssh-ed25519 SECRETPART\r\n",
		"TRAIN_SSH_PUBLIC_KEY=ssh-ed25519\x00SECRETPART\n",
		"TRAIN_SSH_PUBLIC_KEY=ssh\rSECRETPART\n",
	} {
		lp, vp, uid := writeVarsFixture(t, "flight.yaml TRAIN_SSH_PUBLIC_KEY\n", vals)
		code, out, errs := runVarsTest(t, uid, "-list", lp, "-file", vp, "-workflow", "flight.yaml", "-event-name", "workflow_dispatch")
		want := "the variable TRAIN_SSH_PUBLIC_KEY in " + vp + " holds a carriage return or a NUL"
		if code != 2 || out != "" || !strings.Contains(errs, want) {
			t.Errorf("%q: exit %d out %q err %q, want exit 2 and %q", vals, code, out, errs, want)
		}
		if strings.Contains(errs, "SECRETPART") || strings.Contains(errs, "ssh-ed25519") {
			t.Errorf("%q: a value is in the message: %q", vals, errs)
		}
	}
}

// The runner's own list parses, names no "*" and every line is a workflow file.
func TestPushVarsListParses(t *testing.T) {
	f, err := os.Open("../push-vars.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := parseVarsList(f, "push-vars.txt"); err != nil {
		t.Fatal(err)
	}
}

// run-workflow.sh is where the plan reaches act: variables come only from ownci vars (which
// prints nothing for a pull request), and act still gets /dev/null for every file a checkout
// could otherwise hand it (secrets, env, variables, inputs).
func TestRunWorkflowHandsActOnlyTheRunnersFiles(t *testing.T) {
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, flag := range []string{"--secret-file", "--env-file", "--var-file", "--input-file"} {
		if !regexp.MustCompile(`(?m)^[^#\n]*` + flag + ` /dev/null`).MatchString(s) {
			t.Errorf("run-workflow.sh no longer hands act %s /dev/null", flag)
		}
		if n := strings.Count(s, flag+" "); n != 1 {
			t.Errorf("run-workflow.sh passes %s %d times, want once (/dev/null)", flag, n)
		}
	}
	for _, want := range []string{
		`ownci vars -list "$LISTS/push-vars.txt" -file "${OWNCI_VARS_FILE:-/etc/ownci/vars}" -workflow "$wf" -event-name "$EVENT"`,
		`set -- "$@" --var "$v"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("run-workflow.sh lacks %s", want)
		}
	}
	if strings.Contains(s, "--var-file \"") || strings.Contains(s, "--var-file $") {
		t.Error("run-workflow.sh hands act a variables file other than /dev/null")
	}
}
