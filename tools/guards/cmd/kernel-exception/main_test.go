package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/decisionrecord"
)

// today is the transition the dry cut of 21 December 2026 printed and refused,
// the one ADR-0040 allows.
const (
	todayAfter = "rc/20261128T193956Z-2a14ae1"
	todayMoves = "k3s (v1.33.13+k3s2 -> v1.35.10+k3s1)\n" +
		"cilium (cilium=1.19.3 -> cilium=1.20.4)\n" +
		"flux (flux2=2.14.1 -> flux2=2.18.4)\n" +
		"kyverno (kyverno=3.9.2 -> kyverno=3.10.0)\n"
)

// header is the header of a record that allows today's transition.
func header(status, after string, moves ...string) []string {
	lines := []string{"# ADR-0040 - a record", "", "Status: " + status, "Date: 2026-12-21"}
	if after != "" {
		lines = append(lines, "Allows-Kernel-Moves-After: "+after)
	}
	for _, m := range moves {
		lines = append(lines, "Allows-Kernel-Move: "+m)
	}
	return append(lines, "", "## Context", "", "A body that quotes Allows-Kernel-Move: x (a -> b) inside a line holds no field.")
}

func todayLines() []string { return strings.Split(strings.TrimSpace(todayMoves), "\n") }

func rec(num string, lines []string) decisionrecord.Record {
	return decisionrecord.Record{Path: "docs/adr/" + num + "-r.md", Num: num, Lines: lines}
}

func mustMoves(t *testing.T, s string) []move {
	t.Helper()
	m, err := readMoves(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestJudge(t *testing.T) {
	plain := rec("0039", []string{"# ADR-0039", "", "Status: Accepted"})
	fifth := todayMoves + "openbao (openbao=2.4.1 -> openbao=2.5.0)\n"
	other := strings.Replace(todayMoves, "cilium=1.20.4", "cilium=1.20.5", 1)
	three := strings.Replace(todayMoves, "flux (flux2=2.14.1 -> flux2=2.18.4)\n", "", 1)
	for _, c := range []struct {
		name    string
		records []decisionrecord.Record
		after   string
		moved   string
		allowed string // the allowed line, empty when refused
		reason  string // a part of one reason when refused
	}{
		{"today: the accepted record allows exactly the four moves",
			[]decisionrecord.Record{plain, rec("0040", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, todayMoves,
			"allowed by ADR-0040 (docs/adr/0040-r.md): the 4 kernel moves since " + todayAfter + " are the ones it records", ""},
		{"the record's lines in another order allow the same transition",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()[3], todayLines()[1], todayLines()[0], todayLines()[2]))},
			todayAfter, todayMoves,
			"allowed by ADR-0040 (docs/adr/0040-r.md): the 4 kernel moves since " + todayAfter + " are the ones it records", ""},
		{"a fifth component moved",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, fifth, "",
			"openbao (openbao=2.4.1 -> openbao=2.5.0) moved, and docs/adr/0040-r.md does not allow it"},
		{"a component moved to another version",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, other, "",
			"cilium (cilium=1.19.3 -> cilium=1.20.5) moved, and docs/adr/0040-r.md allows only cilium (cilium=1.19.3 -> cilium=1.20.4)"},
		{"a component moved from another version",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, strings.Replace(todayMoves, "kyverno=3.9.2", "kyverno=3.9.1", 1), "",
			"allows only kyverno (kyverno=3.9.2 -> kyverno=3.10.0)"},
		{"a recorded component did not move",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, three, "",
			"docs/adr/0040-r.md allows flux (flux2=2.14.1 -> flux2=2.18.4), which did not move"},
		{"another earlier candidate: the exception holds once",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...))},
			"rc/20261222T010000Z-0000000", todayMoves, "",
			"docs/adr/0040-r.md allows the kernel moves after " + todayAfter + ", not after rc/20261222T010000Z-0000000"},
		{"a record that is not accepted",
			[]decisionrecord.Record{rec("0040", header("Proposed", todayAfter, todayLines()...))},
			todayAfter, todayMoves, "",
			"docs/adr/0040-r.md allows kernel moves but does not hold the line 'Status: Accepted'"},
		{"a record that only mentions the status in its body is not accepted",
			[]decisionrecord.Record{rec("0040", append(header("Superseded", todayAfter, todayLines()...), "Status: Accepted is what it was."))},
			todayAfter, todayMoves, "",
			"does not hold the line 'Status: Accepted'"},
		{"two records allow the same transition",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...)), rec("0041", header("Accepted", todayAfter, todayLines()...))},
			todayAfter, todayMoves, "",
			"2 decision records allow the kernel moves after " + todayAfter + ", at most one may: docs/adr/0040-r.md, docs/adr/0041-r.md"},
		{"an accepted record beside one that is not accepted",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, todayLines()...)), rec("0041", header("Rejected", todayAfter, todayLines()...))},
			todayAfter, todayMoves, "",
			"docs/adr/0041-r.md allows kernel moves but does not hold the line 'Status: Accepted'"},
		{"no record allows kernel moves",
			[]decisionrecord.Record{plain},
			todayAfter, todayMoves, "",
			"no decision record in docs/adr allows kernel moves"},
		{"no record at all",
			nil,
			todayAfter, todayMoves, "",
			"no decision record in docs/adr allows kernel moves"},
		{"moves without the earlier candidate",
			[]decisionrecord.Record{rec("0040", header("Accepted", "", todayLines()...))},
			todayAfter, todayMoves, "",
			"docs/adr/0040-r.md must hold exactly one line 'Allows-Kernel-Moves-After: rc/<id>', it holds 0"},
		{"two earlier candidates in one record",
			[]decisionrecord.Record{rec("0040", append(header("Accepted", todayAfter, todayLines()...), "Allows-Kernel-Moves-After: rc/x"))},
			todayAfter, todayMoves, "",
			"it holds 2"},
		{"a move line that does not read",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, append(todayLines(), "openbao 2.4.1 to 2.5.0")...))},
			todayAfter, todayMoves, "",
			"the line 'Allows-Kernel-Move: openbao 2.4.1 to 2.5.0' is not"},
		{"a component recorded twice",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter, append(todayLines(), "k3s (v1.33.13+k3s2 -> v1.35.10+k3s1)")...))},
			todayAfter, todayMoves, "",
			"docs/adr/0040-r.md names the kernel component k3s twice"},
		{"an earlier candidate without moves allows nothing",
			[]decisionrecord.Record{rec("0040", header("Accepted", todayAfter))},
			todayAfter, todayMoves, "",
			"k3s (v1.33.13+k3s2 -> v1.35.10+k3s1) moved, and docs/adr/0040-r.md does not allow it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			allowed, reasons := judge(c.records, c.after, mustMoves(t, c.moved))
			if allowed != c.allowed {
				t.Fatalf("allowed = %q, want %q (reasons %q)", allowed, c.allowed, reasons)
			}
			if c.allowed != "" {
				if len(reasons) != 0 {
					t.Fatalf("allowed with reasons %q", reasons)
				}
				return
			}
			if len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "\n"), c.reason) {
				t.Fatalf("reasons %q, want one with %q", reasons, c.reason)
			}
		})
	}
}

func TestReadMoves(t *testing.T) {
	m := mustMoves(t, "\ncilium (cilium=1.0.1 -> cilium=1.0.2)\r\n\nnats ( -> nats=2.0.0)\n")
	want := []move{{"cilium", "cilium=1.0.1", "cilium=1.0.2"}, {"nats", "", "nats=2.0.0"}}
	if len(m) != len(want) || m[0] != want[0] || m[1] != want[1] {
		t.Fatalf("moves %v, want %v", m, want)
	}
	for _, bad := range []string{"", "\n\n", "cilium 1.0.1 -> 1.0.2\n", "cilium (a -> b)\ncilium (a -> c)\n"} {
		if _, err := readMoves(strings.NewReader(bad)); err == nil {
			t.Errorf("readMoves(%q) gave no error", bad)
		}
	}
}

// TestTheRecordInTheTreeAllowsToday reads ADR-0040 as it stands in this tree:
// its lines are exactly the moves the cut printed on 21 December 2026.
func TestTheRecordInTheTreeAllowsToday(t *testing.T) {
	const p = "../../../../docs/adr/0040-one-recorded-exception-to-the-one-kernel-component-rule.md"
	text, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(text), "\n") {
		lines = append(lines, strings.TrimRight(l, " \t\r"))
	}
	r := decisionrecord.Record{Path: "docs/adr/0040-one-recorded-exception-to-the-one-kernel-component-rule.md", Num: "0040", Lines: lines}
	allowed, reasons := judge([]decisionrecord.Record{r}, todayAfter, mustMoves(t, todayMoves))
	if allowed == "" {
		t.Fatalf("ADR-0040 does not allow today's transition: %q", reasons)
	}
	if _, reasons := judge([]decisionrecord.Record{r}, todayAfter, mustMoves(t, todayMoves+"openbao (a -> b)\n")); len(reasons) == 0 {
		t.Fatal("ADR-0040 allows a fifth component")
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=t",
		"GIT_CONFIG_KEY_1=user.email", "GIT_CONFIG_VALUE_1=t@example.invalid",
		"GIT_CONFIG_KEY_2=commit.gpgsign", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=core.hooksPath", "GIT_CONFIG_VALUE_3=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestRun runs the command on a repository: the records are read at -rev, not
// from the work tree.
func TestRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	adr := filepath.Join(dir, "docs", "adr")
	if err := os.MkdirAll(adr, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adr, "README.md"), []byte("Allows-Kernel-Moves-After: rc/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "no record")
	before := gitIn(t, dir, "rev-parse", "HEAD")
	text := strings.Join(header("Accepted", todayAfter, todayLines()...), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(adr, "0040-k.md"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "the record")
	after := gitIn(t, dir, "rev-parse", "HEAD")

	for _, c := range []struct {
		name  string
		args  []string
		stdin string
		code  int
		out   string
	}{
		{"allowed at the commit of the record", []string{"-root", dir, "-rev", after, "-after", todayAfter}, todayMoves, 0,
			"allowed by ADR-0040 (docs/adr/0040-k.md): the 4 kernel moves since " + todayAfter + " are the ones it records\n"},
		{"refused at the commit before it, the README is no record", []string{"-root", dir, "-rev", before, "-after", todayAfter}, todayMoves, 1,
			"no decision record in docs/adr allows kernel moves\n"},
		{"refused with a fifth component", []string{"-root", dir, "-rev", after, "-after", todayAfter}, todayMoves + "nats (nats=1 -> nats=2)\n", 1,
			"nats (nats=1 -> nats=2) moved, and docs/adr/0040-k.md does not allow it\n"},
		{"no move on the input", []string{"-root", dir, "-rev", after, "-after", todayAfter}, "", 2, ""},
		{"a move that does not read", []string{"-root", dir, "-rev", after, "-after", todayAfter}, "k3s v1 v2\n", 2, ""},
		{"no commit", []string{"-root", dir, "-after", todayAfter}, todayMoves, 2, ""},
		{"no earlier candidate", []string{"-root", dir, "-rev", after}, todayMoves, 2, ""},
		{"an earlier candidate that is no rc/ tag", []string{"-root", dir, "-rev", after, "-after", "20261128T193956Z-2a14ae1"}, todayMoves, 2, ""},
		{"an unknown commit", []string{"-root", dir, "-rev", "0000000000000000000000000000000000000000", "-after", todayAfter}, todayMoves, 2, ""},
		{"an unknown flag", []string{"-allow-all"}, todayMoves, 2, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(c.args, strings.NewReader(c.stdin), &out, &errb)
			if code != c.code || out.String() != c.out {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit %d, stdout %q", code, out.String(), errb.String(), c.code, c.out)
			}
			if code == 2 && errb.Len() == 0 {
				t.Fatal("exit 2 without an error on stderr")
			}
		})
	}
}
